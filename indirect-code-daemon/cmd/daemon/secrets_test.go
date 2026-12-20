package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

func withFastSecretsKDF(t *testing.T) {
	t.Helper()
	prev := secretsPBKDF2IterationsOverride.Swap(2000)
	t.Cleanup(func() {
		secretsPBKDF2IterationsOverride.Store(prev)
	})
}

func toStringSlice(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func TestNormalizeSecretName(t *testing.T) {
	valid := []struct {
		raw  string
		want string
	}{
		{"myApiKey", "MY_API_KEY"},
		{"my-api-key", "MY_API_KEY"},
		{"my api key", "MY_API_KEY"},
		{"stripe.secret key", "STRIPE_SECRET_KEY"},
		{"stripe.secretKey", "STRIPE_SECRET_KEY"},
		{"openAI_key", "OPEN_AI_KEY"},
		{"openAIKey", "OPEN_AI_KEY"},
		{"HTTPSProxy", "HTTPS_PROXY"},
		{"getHTTPResponse", "GET_HTTP_RESPONSE"},
		{"MY_API_KEY", "MY_API_KEY"},
		{"  already_VALID_123  ", "ALREADY_VALID_123"},
		{"---my__key---", "MY_KEY"},
		{"a", "A"},
		{strings.Repeat("A", 128), strings.Repeat("A", 128)},
	}
	for _, tc := range valid {
		got, err := NormalizeSecretName(tc.raw)
		if err != nil {
			t.Errorf("NormalizeSecretName(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeSecretName(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"___",
		"---...",
		"123_KEY",
		"9API",
		"café",
		"ação",
		"chave_ç",
		"über_key",
		"API_🔑",
		"🔥KEY",
		"KEY\u00a0NAME",
		"MY\nKEY",
		"MY\tKEY",
		"MY\x00KEY",
		"MY\x7fKEY",
		"MY$KEY",
		"MY:KEY",
		"MY=KEY",
		"MY/KEY",
		"MY@KEY",
		strings.Repeat("A", 129),
	}
	for _, raw := range invalid {
		if got, err := NormalizeSecretName(raw); err == nil {
			t.Errorf("NormalizeSecretName(%q) = %q, want error", raw, got)
		}
	}

	if _, err := validateAndNormalizeSecrets([]SecretEntry{
		{Name: "my-api-key", Value: "v1"},
		{Name: "myApiKey", Value: "v2"},
	}); err == nil || !strings.Contains(err.Error(), "MY_API_KEY") {
		t.Fatalf("expected duplicate error naming MY_API_KEY, got %v", err)
	}
}

func TestEncryptedVaultLifecycleAndDiskSecurity(t *testing.T) {
	withFastSecretsKDF(t)
	dir := t.TempDir()
	st := newSecretsStore(dir)

	cfg, locked, count := st.Status()
	if cfg || locked || count != 0 {
		t.Fatalf("fresh vault status = (%v, %v, %d), want (false, false, 0)", cfg, locked, count)
	}

	// Password length enforced.
	if _, err := st.Setup("short"); err == nil {
		t.Fatal("expected short password rejection")
	}
	if _, err := st.Setup("master-pass-1"); err != nil {
		t.Fatalf("Setup failed: %v", err)
	}
	if _, err := st.Setup("master-pass-1"); err == nil {
		t.Fatal("expected second Setup to fail when already configured")
	}

	vaultPath := filepath.Join(dir, secretsFileName)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(vaultPath)
		if err != nil {
			t.Fatalf("stat vault: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("vault file perm = %o, want 0600", perm)
		}
	}

	saved, err := st.SetSecrets([]SecretEntry{
		{Name: "myApiKey", Value: "sk-live-secret-9999", Ask: false},
		{Name: "db-pass", Value: "p@ss:w=rd", Ask: true},
	})
	if err != nil {
		t.Fatalf("SetSecrets failed: %v", err)
	}
	if len(saved) != 2 || saved[0].Name != "MY_API_KEY" || saved[1].Name != "DB_PASS" || !saved[1].Ask {
		t.Fatalf("unexpected saved entries: %+v", saved)
	}

	// Verify encrypted on-disk envelope contains ZERO plaintext secret names or values.
	rawDiskBytes, err := os.ReadFile(vaultPath)
	if err != nil {
		t.Fatalf("read vault: %v", err)
	}
	rawDisk := string(rawDiskBytes)
	for _, forbidden := range []string{"MY_API_KEY", "sk-live-secret-9999", "DB_PASS", "p@ss:w=rd"} {
		if strings.Contains(rawDisk, forbidden) {
			t.Fatalf("on-disk secrets.json leaked plaintext %q!", forbidden)
		}
	}
	var env1 secretsDiskEnvelope
	if err := json.Unmarshal(rawDiskBytes, &env1); err != nil {
		t.Fatalf("unmarshal vault envelope: %v", err)
	}
	if env1.Version != 3 || env1.KDF != "pbkdf2-sha256" || env1.Cipher != "aes-256-gcm" || env1.PWWrapNonce == "" || env1.PWWrapCT == "" {
		t.Fatalf("unexpected vault envelope header: %+v", env1)
	}
	salt1, err := base64.StdEncoding.DecodeString(env1.Salt)
	if err != nil || len(salt1) != 16 {
		t.Fatalf("expected 16B base64 salt, got len=%d err=%v", len(salt1), err)
	}
	nonce1, err := base64.StdEncoding.DecodeString(env1.Nonce)
	if err != nil || len(nonce1) != 12 {
		t.Fatalf("expected 12B base64 nonce, got len=%d err=%v", len(nonce1), err)
	}

	// Second save must generate a fresh random nonce.
	if _, err := st.SetSecrets(saved); err != nil {
		t.Fatalf("second SetSecrets failed: %v", err)
	}
	rawDiskBytes2, _ := os.ReadFile(vaultPath)
	var env2 secretsDiskEnvelope
	_ = json.Unmarshal(rawDiskBytes2, &env2)
	if env2.Nonce == env1.Nonce {
		t.Fatal("expected fresh random nonce on every save")
	}

	// Invalid save must NOT mutate disk or RAM.
	if _, err := st.SetSecrets([]SecretEntry{{Name: "café", Value: "bad"}}); err == nil {
		t.Fatal("expected non-ASCII save error")
	}
	if st.Count() != 2 {
		t.Fatalf("RAM mutated after failed SetSecrets: count=%d", st.Count())
	}

	// Simulate daemon restart: boots configured & locked with 0 active secrets.
	reloaded := newSecretsStore(dir)
	cfg, locked, count = reloaded.Status()
	if !cfg || !locked || count != 0 {
		t.Fatalf("reloaded vault status = (%v, %v, %d), want (true, true, 0)", cfg, locked, count)
	}
	if _, err := reloaded.SetSecrets(saved); err == nil {
		t.Fatal("SetSecrets must fail while locked")
	}
	if _, err := reloaded.Unlock("wrong-password"); err == nil || !strings.Contains(err.Error(), "Incorrect vault password") {
		t.Fatalf("expected Incorrect vault password error, got %v", err)
	}
	unlocked, err := reloaded.Unlock("master-pass-1")
	if err != nil {
		t.Fatalf("Unlock failed: %v", err)
	}
	if len(unlocked) != 2 || unlocked[0].Value != "sk-live-secret-9999" || unlocked[1].Value != "p@ss:w=rd" {
		t.Fatalf("unlocked entries mismatch: %+v", unlocked)
	}

	// Lock zeroes derived key bytes in RAM and disables substitution/redaction.
	reloaded.mu.Lock()
	keyAlias := reloaded.key
	reloaded.mu.Unlock()
	reloaded.Lock()
	for i, b := range keyAlias {
		if b != 0 {
			t.Fatalf("derived key byte %d was not zeroed on Lock()", i)
		}
	}
	if cfg, locked, count := reloaded.Status(); !cfg || !locked || count != 0 {
		t.Fatalf("post-lock status = (%v, %v, %d), want (true, true, 0)", cfg, locked, count)
	}
	if got := reloaded.RedactText("sk-live-secret-9999"); got != "sk-live-secret-9999" {
		t.Fatalf("locked vault must not redact, got %q", got)
	}
	if out, matched, err := substituteSecretsInJSON(json.RawMessage(`{"a":"$[SECRET:MY_API_KEY]$"}`), reloaded.snapshot()); err != nil || len(matched) != 0 || string(out) != `{"a":"$[SECRET:MY_API_KEY]$"}` {
		t.Fatalf("locked vault must not substitute: out=%s matched=%+v err=%v", string(out), matched, err)
	}

	// ChangePassword: wrong current fails; right current re-encrypts with fresh salt+nonce and stays unlocked.
	if _, err := reloaded.ChangePassword("wrong", "new-strong-pass"); err == nil {
		t.Fatal("expected ChangePassword with wrong current password to fail")
	}
	if _, err := reloaded.ChangePassword("master-pass-1", "123"); err == nil {
		t.Fatal("expected ChangePassword with short new password to fail")
	}
	changed, err := reloaded.ChangePassword("master-pass-1", "new-strong-pass-2")
	if err != nil {
		t.Fatalf("ChangePassword failed: %v", err)
	}
	if len(changed) != 2 || reloaded.Count() != 2 {
		t.Fatalf("ChangePassword should keep vault unlocked with 2 entries, got %+v", changed)
	}
	rawDiskBytes3, _ := os.ReadFile(vaultPath)
	var env3 secretsDiskEnvelope
	_ = json.Unmarshal(rawDiskBytes3, &env3)
	if env3.Salt == env1.Salt || env3.Nonce == env2.Nonce {
		t.Fatal("ChangePassword must generate fresh salt and fresh nonce")
	}
	reloaded.Lock()
	if _, err := reloaded.Unlock("master-pass-1"); err == nil {
		t.Fatal("old password must fail after ChangePassword")
	}
	if _, err := reloaded.Unlock("new-strong-pass-2"); err != nil {
		t.Fatalf("new password failed unlock: %v", err)
	}

	// Reset deletes disk vault and clears RAM.
	if err := reloaded.Reset(); err != nil {
		t.Fatalf("Reset failed: %v", err)
	}
	if _, err := os.Stat(vaultPath); !os.IsNotExist(err) {
		t.Fatalf("expected secrets.json deleted on Reset, stat err=%v", err)
	}
	if cfg, locked, count := reloaded.Status(); cfg || locked || count != 0 {
		t.Fatalf("post-reset status = (%v, %v, %d), want (false, false, 0)", cfg, locked, count)
	}
}

func TestSecretsWSRPCsAndConfigPull(t *testing.T) {
	withFastSecretsKDF(t)
	h := newWSHarness(t)

	nextSecretsData := func(from int, reqID string) (map[string]any, int) {
		t.Helper()
		return waitEventTimeout(t, h, from, 5*time.Second, func(m map[string]any) bool {
			return m["type"] == "secrets_data" && m["requestId"] == reqID
		})
	}
	pullConfig := func(reqID string) map[string]any {
		t.Helper()
		h.mu.Lock()
		from := len(h.sent)
		h.mu.Unlock()
		h.send(map[string]any{"type": "pull", "collection": "config", "id": reqID})
		ev, _ := waitEventTimeout(t, h, from, 5*time.Second, func(m map[string]any) bool {
			return m["type"] == "pull-response" && m["collection"] == "config"
		})
		items, _ := ev["items"].([]map[string]any)
		if len(items) != 1 {
			t.Fatalf("expected 1 config pull item, got %+v", ev)
		}
		return items[0]
	}

	// 1. Unconfigured initial state.
	h.send(map[string]any{"type": "get_secrets", "requestId": "g1"})
	ev, cur := nextSecretsData(0, "g1")
	if ev["configured"] != false || ev["locked"] != false {
		t.Fatalf("initial get_secrets = %+v", ev)
	}
	if _, has := ev["secrets"]; has {
		t.Fatalf("unconfigured secrets_data must omit secrets field: %+v", ev)
	}
	cfgItem := pullConfig("c1")
	if cfgItem["secretsConfigured"] != false || cfgItem["secretsLocked"] != false || cfgItem["secretsCount"] != 0 {
		t.Fatalf("initial config pull secrets metadata = %+v", cfgItem)
	}

	// 2. Setup vault.
	h.send(map[string]any{"type": "secrets_setup", "requestId": "s1", "password": "vault-password-1"})
	ev, cur = nextSecretsData(cur, "s1")
	if ev["configured"] != true || ev["locked"] != false || ev["error"] != "" {
		t.Fatalf("setup failed: %+v", ev)
	}
	if entries, ok := ev["secrets"].([]SecretEntry); !ok || len(entries) != 0 {
		t.Fatalf("setup should emit empty SecretEntry slice, got %#v", ev["secrets"])
	}

	// 3. Invalid set_secrets rejected cleanly.
	h.send(map[string]any{
		"type":      "set_secrets",
		"requestId": "bad1",
		"secrets":   []map[string]any{{"name": "ação", "value": "x", "ask": false}},
	})
	ev, cur = nextSecretsData(cur, "bad1")
	if errStr, _ := ev["error"].(string); errStr == "" {
		t.Fatalf("expected validation error for non-ASCII secret name: %+v", ev)
	}

	// 4. Valid set_secrets normalizes keys and config pull exposes ONLY counts/booleans (zero names/values).
	h.send(map[string]any{
		"type":      "set_secrets",
		"requestId": "set1",
		"secrets": []map[string]any{
			{"name": "myApiKey", "value": "sk-super-secret-value", "ask": false},
			{"name": "stripe.key", "value": "rk_live_99999", "ask": true},
		},
	})
	ev, cur = nextSecretsData(cur, "set1")
	if ev["error"] != "" {
		t.Fatalf("set_secrets failed: %+v", ev)
	}
	entries := ev["secrets"].([]SecretEntry)
	if len(entries) != 2 || entries[0].Name != "MY_API_KEY" || entries[1].Name != "STRIPE_KEY" || !entries[1].Ask {
		t.Fatalf("unexpected set_secrets entries: %+v", entries)
	}

	cfgItem = pullConfig("c2")
	if cfgItem["secretsConfigured"] != true || cfgItem["secretsLocked"] != false || cfgItem["secretsCount"] != 2 {
		t.Fatalf("unlocked config pull secrets metadata = %+v", cfgItem)
	}
	cfgJSON, _ := json.Marshal(cfgItem)
	for _, forbidden := range []string{"MY_API_KEY", "STRIPE_KEY", "sk-super-secret-value", "rk_live_99999"} {
		if strings.Contains(string(cfgJSON), forbidden) {
			t.Fatalf("config pull leaked %q: %s", forbidden, string(cfgJSON))
		}
	}

	// 5. Lock vault -> hides secrets, config pull reports locked=true & count=0.
	h.send(map[string]any{"type": "secrets_lock", "requestId": "lock1"})
	ev, cur = nextSecretsData(cur, "lock1")
	if ev["configured"] != true || ev["locked"] != true || ev["error"] != "" {
		t.Fatalf("lock failed: %+v", ev)
	}
	if _, has := ev["secrets"]; has {
		t.Fatalf("locked secrets_data must omit secrets field: %+v", ev)
	}
	cfgItem = pullConfig("c3")
	if cfgItem["secretsConfigured"] != true || cfgItem["secretsLocked"] != true || cfgItem["secretsCount"] != 0 {
		t.Fatalf("locked config pull = %+v", cfgItem)
	}

	// 6. Unlock with wrong password fails, right password succeeds.
	h.send(map[string]any{"type": "secrets_unlock", "requestId": "u_bad", "password": "wrong"})
	ev, cur = nextSecretsData(cur, "u_bad")
	if ev["locked"] != true || ev["error"] != "Incorrect vault password" {
		t.Fatalf("wrong unlock reply = %+v", ev)
	}
	h.send(map[string]any{"type": "secrets_unlock", "requestId": "u_ok", "password": "vault-password-1"})
	ev, cur = nextSecretsData(cur, "u_ok")
	if ev["locked"] != false || ev["error"] != "" || len(ev["secrets"].([]SecretEntry)) != 2 {
		t.Fatalf("unlock failed: %+v", ev)
	}

	// 7. Change password + lock + unlock with new password.
	h.send(map[string]any{
		"type":            "secrets_change_password",
		"requestId":       "cp1",
		"currentPassword": "vault-password-1",
		"newPassword":     "vault-password-2",
	})
	ev, cur = nextSecretsData(cur, "cp1")
	if ev["locked"] != false || ev["error"] != "" {
		t.Fatalf("change_password failed: %+v", ev)
	}
	h.send(map[string]any{"type": "secrets_lock", "requestId": "lock2"})
	_, cur = nextSecretsData(cur, "lock2")
	h.send(map[string]any{"type": "secrets_unlock", "requestId": "u2", "password": "vault-password-2"})
	ev, cur = nextSecretsData(cur, "u2")
	if ev["locked"] != false || ev["error"] != "" || len(ev["secrets"].([]SecretEntry)) != 2 {
		t.Fatalf("unlock with new password failed: %+v", ev)
	}

	// 8. Reset clears everything.
	h.send(map[string]any{"type": "secrets_reset", "requestId": "rst1"})
	ev, _ = nextSecretsData(cur, "rst1")
	if ev["configured"] != false || ev["locked"] != false || ev["error"] != "" {
		t.Fatalf("reset failed: %+v", ev)
	}
	cfgItem = pullConfig("c4")
	if cfgItem["secretsConfigured"] != false || cfgItem["secretsLocked"] != false || cfgItem["secretsCount"] != 0 {
		t.Fatalf("post-reset config pull = %+v", cfgItem)
	}
}

func TestSecretSubstitutionAndReverseRedaction(t *testing.T) {
	withFastSecretsKDF(t)
	dir := t.TempDir()
	st := newSecretsStore(dir)

	// Zero-overhead no-op when unconfigured/empty.
	orig := json.RawMessage(`{"cmd":"echo $[SECRET:ANY]$"}`)
	out, matched, err := substituteSecretsInJSON(orig, st.snapshot())
	if err != nil || len(matched) != 0 || string(out) != string(orig) {
		t.Fatalf("empty store should no-op: out=%s matched=%+v err=%v", string(out), matched, err)
	}

	if _, err := st.Setup("test-pass-123"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetSecrets([]SecretEntry{
		{Name: "API_KEY", Value: "sk-live-\"quoted\"\\slash\nline2", Ask: false},
		{Name: "LONG_TOKEN", Value: "sk-live-1234567890", Ask: false},
		{Name: "SHORT_TOKEN", Value: "1234", Ask: false},
		{Name: "PREFIX_TRAP", Value: "=sk", Ask: false},
		{Name: "WORD_SECRET", Value: "SECRET", Ask: false},
		{Name: "EMPTY_VAL", Value: "", Ask: false},
		{Name: "INDIRECT_REF", Value: "points-to-$[SECRET:LONG_TOKEN]$", Ask: false},
	}); err != nil {
		t.Fatal(err)
	}

	// Nested JSON + special JSON-escaped chars + unknown placeholder untouched + big int preserved.
	nested := json.RawMessage(`{"headers":{"Authorization":"Bearer $[SECRET:API_KEY]$"},"args":["$[SECRET:NOPE]$","$[SECRET:LONG_TOKEN]$"],"id":9007199254740993}`)
	sub, matched, err := substituteSecretsInJSON(nested, st.snapshot())
	if err != nil {
		t.Fatalf("substitute failed: %v", err)
	}
	if !json.Valid(sub) {
		t.Fatalf("substituted JSON is invalid: %s", string(sub))
	}
	if len(matched) != 2 {
		t.Fatalf("expected 2 matched secrets, got %+v", matched)
	}
	var decoded struct {
		Headers map[string]string `json:"headers"`
		Args    []string          `json:"args"`
		ID      json.Number       `json:"id"`
	}
	dec := json.NewDecoder(strings.NewReader(string(sub)))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		t.Fatalf("decode substituted JSON: %v", err)
	}
	if decoded.Headers["Authorization"] != "Bearer sk-live-\"quoted\"\\slash\nline2" {
		t.Fatalf("special chars mangled: %q", decoded.Headers["Authorization"])
	}
	if decoded.Args[0] != "$[SECRET:NOPE]$" {
		t.Fatalf("non-existent placeholder should stay untouched, got %q", decoded.Args[0])
	}
	if decoded.Args[1] != "sk-live-1234567890" {
		t.Fatalf("LONG_TOKEN mismatch: %q", decoded.Args[1])
	}
	if decoded.ID.String() != "9007199254740993" {
		t.Fatalf("large integer corrupted: %s", decoded.ID.String())
	}

	// Single-pass substitution must NOT trigger second-order expansion.
	sub2, matched2, err := substituteSecretsInJSON(json.RawMessage(`{"v":"$[SECRET:INDIRECT_REF]$"}`), st.snapshot())
	if err != nil {
		t.Fatal(err)
	}
	if len(matched2) != 1 || matched2[0].Name != "INDIRECT_REF" {
		t.Fatalf("second-order secret matched unexpectedly: %+v", matched2)
	}
	if !strings.Contains(string(sub2), "points-to-$[SECRET:LONG_TOKEN]$") || strings.Contains(string(sub2), "sk-live-1234567890") {
		t.Fatalf("second-order expansion occurred: %s", string(sub2))
	}

	// Longest-value-first reverse redaction with overlapping values & placeholder collision protection.
	in := "token=sk-live-1234567890 short=1234 multi=sk-live-\"quoted\"\\slash\nline2"
	got := st.RedactText(in)
	want := "token=$[SECRET:LONG_TOKEN]$ short=$[SECRET:SHORT_TOKEN]$ multi=$[SECRET:API_KEY]$"
	if got != want {
		t.Fatalf("RedactText:\n got: %q\nwant: %q", got, want)
	}

	// ToolResult redaction across Content, Attrs, and nested Details + redaction note ONLY when replaced.
	tr := st.RedactToolResult(core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: "val=sk-live-1234567890"}},
		Attrs:   []core.Attr{{Key: "info", Value: "1234"}},
		Details: map[string]any{
			"str":   "sk-live-1234567890",
			"slice": []any{"a", map[string]any{"k": "sk-live-1234567890"}},
			"raw":   json.RawMessage(`{"x":"sk-live-1234567890"}`),
		},
	})
	trJSON, _ := json.Marshal(tr)
	if strings.Contains(string(trJSON), "sk-live-1234567890") || strings.Contains(string(trJSON), "1234") {
		t.Fatalf("RedactToolResult leaked secret: %s", string(trJSON))
	}
	if !strings.Contains(string(trJSON), "$[SECRET:LONG_TOKEN]$") || !strings.Contains(string(trJSON), "$[SECRET:SHORT_TOKEN]$") {
		t.Fatalf("RedactToolResult missing placeholders: %s", string(trJSON))
	}
	redactedText := tr.Content[0].(provider.TextBlock).Text
	if !strings.Contains(redactedText, secretRedactionOutputNote) {
		t.Fatalf("expected redaction note when secret value was replaced, got: %q", redactedText)
	}
	// Idempotent: re-running RedactToolResult must NOT duplicate the note.
	trAgain := st.RedactToolResult(tr)
	if strings.Count(trAgain.Content[0].(provider.TextBlock).Text, "automatically redacted to `$[SECRET:NAME]$`") != 1 {
		t.Fatalf("redaction note duplicated on second pass: %q", trAgain.Content[0].(provider.TextBlock).Text)
	}
	// Unredacted tool result MUST NOT contain the note even when vault is unlocked.
	cleanRes := st.RedactToolResult(core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: "ordinary clean output without any credentials"}},
	})
	cleanText := cleanRes.Content[0].(provider.TextBlock).Text
	if strings.Contains(cleanText, "automatically redacted") || cleanText != "ordinary clean output without any credentials" {
		t.Fatalf("unredacted tool result should NOT have redaction note, got: %q", cleanText)
	}

	// Exempt coordination/LLM tools must stay verbatim.
	for _, exempt := range []string{"swarm", "post_message", "invoke_subagent", "send_message", "finish_entire_request", "checkpoint", "todo", "explore", "widget_set"} {
		if !isSecretSubstitutionExemptTool(exempt) {
			t.Errorf("expected %q to be exempt from plaintext substitution", exempt)
		}
	}
	for _, execTool := range []string{"bash", "run_code", "write", "edit", "fetch_url", "call_mcp_tool", "mcp__demo__run"} {
		if isSecretSubstitutionExemptTool(execTool) {
			t.Errorf("expected %q to participate in secret substitution", execTool)
		}
	}
}

func TestSecretsEndToEndToolExecutionAutoAndAsk(t *testing.T) {
	withFastSecretsKDF(t)
	skillRegistry().initFrom(t.TempDir())

	const autoVal = "sk-auto-live-secret-4242" // len == 24
	const askVal = "sk-ask-prod-secret-7777"

	work := t.TempDir()
	outFileAuto := filepath.Join(work, "auto.txt")
	outFileAsk := filepath.Join(work, "ask.txt")

	var reqMu sync.Mutex
	var capturedBodies []string
	var globalSeq int
	var stepIdx int
	var steps []sseStep

	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/messages") {
			bodyBytes, _ := io.ReadAll(r.Body)
			reqMu.Lock()
			capturedBodies = append(capturedBodies, string(bodyBytes))
			seq := stepIdx
			stepIdx++
			globalSeq++
			wireSeq := globalSeq
			var cur sseStep
			if seq < len(steps) {
				cur = steps[seq]
			} else {
				cur = sseStep{toolName: "finish_entire_request", input: map[string]any{"final_message_to_user": "all done"}}
			}
			reqMu.Unlock()
			writeSSEResponse(w, wireSeq, cur)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"id":"m","limit":{"context":100000,"output":4096}}]}`))
	}))
	defer gw.Close()

	h := newWSHarness(t)
	cfg := &DaemonConfig{
		HostID:      "h",
		GatewayURL:  gw.URL,
		DaemonToken: "tok",
		Settings: HarnessSettings{
			DefaultAccess: "full",
			NoAutoTitle:   true,
		},
	}
	if err := saveDaemonConfig(h.dir, cfg); err != nil {
		t.Fatal(err)
	}
	h.cfg.store(cfg)

	// Configure & unlock encrypted vault with one ask:false and one ask:true secret.
	if _, err := h.server.secretsStore().Setup("e2e-vault-pass"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.server.secretsStore().SetSecrets([]SecretEntry{
		{Name: "MY_API_KEY", Value: autoVal, Ask: false},
		{Name: "PROD_TOKEN", Value: askVal, Ask: true},
	}); err != nil {
		t.Fatal(err)
	}

	// Create full-access session (even in full/YOLO mode, ask:true secret MUST still prompt!).
	h.send(map[string]any{
		"type":      "create_session",
		"requestId": "c1",
		"cwd":       work,
		"title":     "secrets-e2e",
		"model":     "m",
		"options": map[string]any{
			"mode":   "agentic",
			"access": "full",
			"effort": "none",
			"skills": []map[string]any{{"name": "build"}},
		},
	})
	created, cur := waitEventTimeout(t, h, 0, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "session_created" && m["requestId"] == "c1"
	})
	sid := created["session"].(map[string]any)["id"].(string)

	// ---- Scenario 1: ask: false -> real write + real bash + real read round-trip ----
	reqMu.Lock()
	stepIdx = 0
	capturedBodies = nil
	steps = []sseStep{
		{toolName: "write", input: map[string]any{"path": outFileAuto, "content": "KEY=$[SECRET:MY_API_KEY]$\n"}},
		{toolName: "bash", input: map[string]any{
			"command": "v='$[SECRET:MY_API_KEY]$'; printf 'len=%d val=%s\\n' \"${#v}\" \"$v\"",
			"summary": "Check secret length and echo",
		}},
		{toolName: "read", input: map[string]any{"path": outFileAuto}},
		{toolName: "finish_entire_request", input: map[string]any{"final_message_to_user": "wrote $[SECRET:MY_API_KEY]$"}},
	}
	reqMu.Unlock()

	h.send(map[string]any{"type": "prompt", "sessionId": sid, "text": "Write $[SECRET:MY_API_KEY]$, check via bash, and read it back"})
	_, cur = waitEventTimeout(t, h, cur, 15*time.Second, func(m map[string]any) bool {
		return m["type"] == "session_status" && m["sessionId"] == sid && m["status"] == "idle"
	})

	// Disk file MUST contain the REAL secret value.
	writtenAuto, err := os.ReadFile(outFileAuto)
	if err != nil {
		t.Fatalf("read written auto.txt: %v", err)
	}
	if string(writtenAuto) != "KEY="+autoVal+"\n" {
		t.Fatalf("written file = %q, want %q", string(writtenAuto), "KEY="+autoVal+"\n")
	}

	// LLM requests (including bash stdout AND read tool result sent back to the model!)
	// MUST show real secret length (len=24), redacted $[SECRET:MY_API_KEY]$, and ZERO raw secret bytes!
	reqMu.Lock()
	bodiesSnap := append([]string(nil), capturedBodies...)
	reqMu.Unlock()
	if len(bodiesSnap) < 4 {
		t.Fatalf("expected >= 4 LLM requests, got %d", len(bodiesSnap))
	}
	for i, body := range bodiesSnap {
		if strings.Contains(body, autoVal) {
			t.Fatalf("LLM request %d leaked raw secret!", i)
		}
	}
	if !strings.Contains(bodiesSnap[2], "len=24 val=$[SECRET:MY_API_KEY]$") {
		t.Fatalf("bash stdout in LLM context should prove real len=24 and redact value to placeholder, got: %s", bodiesSnap[2])
	}
	if !strings.Contains(bodiesSnap[2], "automatically redacted to `$[SECRET:NAME]$`") {
		t.Fatalf("expected runtime redaction note on redacted bash output, got: %s", bodiesSnap[2])
	}
	if !strings.Contains(bodiesSnap[3], "KEY=$[SECRET:MY_API_KEY]$") {
		t.Fatalf("read tool result sent to LLM was not redacted back to placeholder: %s", bodiesSnap[3])
	}
	if !strings.Contains(bodiesSnap[3], "automatically redacted to `$[SECRET:NAME]$`") {
		t.Fatalf("expected runtime redaction note on redacted read output, got: %s", bodiesSnap[3])
	}

	// Live WS events MUST contain ZERO raw secret bytes.
	h.mu.Lock()
	for i, ev := range h.sent {
		b, _ := json.Marshal(ev)
		if strings.Contains(string(b), autoVal) {
			h.mu.Unlock()
			t.Fatalf("WS event %d leaked raw secret: %s", i, string(b))
		}
	}
	h.mu.Unlock()

	// Persisted session transcript & WAL on disk MUST contain ZERO raw secret bytes.
	assertNoSecretInDir(t, h.dir, autoVal)

	// ---- Scenario 2: ask: true -> DENY blocks execution ----
	reqMu.Lock()
	stepIdx = 0
	capturedBodies = nil
	steps = []sseStep{
		{toolName: "write", input: map[string]any{"path": outFileAsk, "content": "PROD=$[SECRET:PROD_TOKEN]$\n"}},
		{toolName: "finish_entire_request", input: map[string]any{"final_message_to_user": "denied"}},
	}
	reqMu.Unlock()

	h.send(map[string]any{"type": "prompt", "sessionId": sid, "text": "Write $[SECRET:PROD_TOKEN]$"})
	apprEv, cur := waitEventTimeout(t, h, cur, 10*time.Second, func(m map[string]any) bool {
		return m["type"] == "tool_approval_request" && m["sessionId"] == sid
	})
	apprJSON, _ := json.Marshal(apprEv)
	if strings.Contains(string(apprJSON), askVal) {
		t.Fatalf("approval request leaked raw secret value: %s", string(apprJSON))
	}
	if apprEv["capability"] != "secret" || apprEv["target"] != "$[SECRET:PROD_TOKEN]$" || apprEv["risk"] != "high" {
		t.Fatalf("unexpected secret approval metadata: %s", string(apprJSON))
	}
	if apprEv["canAllowSession"] != false || apprEv["canAllowAlways"] != false {
		t.Fatalf("secret approval must disable session/always persistence: %s", string(apprJSON))
	}

	// Deny the secret usage.
	h.send(map[string]any{
		"type":      "tool_approval_response",
		"sessionId": sid,
		"callId":    apprEv["callId"],
		"approved":  false,
		"decision":  "deny",
	})
	_, cur = waitEventTimeout(t, h, cur, 10*time.Second, func(m map[string]any) bool {
		return m["type"] == "session_status" && m["sessionId"] == sid && m["status"] == "idle"
	})
	if _, err := os.Stat(outFileAsk); !os.IsNotExist(err) {
		t.Fatalf("denied secret tool call must NOT have written %s", outFileAsk)
	}
	reqMu.Lock()
	if len(capturedBodies) < 2 || !strings.Contains(capturedBodies[1], "Secret usage denied by user") {
		t.Fatalf("expected denial message in tool result, got %+v", capturedBodies)
	}
	reqMu.Unlock()

	// ---- Scenario 3: ask: true -> APPROVE executes with real value, redacts output, never persists always-grant ----
	reqMu.Lock()
	stepIdx = 0
	capturedBodies = nil
	steps = []sseStep{
		{toolName: "write", input: map[string]any{"path": outFileAsk, "content": "PROD=$[SECRET:PROD_TOKEN]$\n"}},
		{toolName: "read", input: map[string]any{"path": outFileAsk}},
		{toolName: "write", input: map[string]any{"path": outFileAsk, "content": "PROD2=$[SECRET:PROD_TOKEN]$\n"}},
		{toolName: "finish_entire_request", input: map[string]any{"final_message_to_user": "approved"}},
	}
	reqMu.Unlock()

	h.send(map[string]any{"type": "prompt", "sessionId": sid, "text": "Now write $[SECRET:PROD_TOKEN]$ twice"})
	apprEv1, cur := waitEventTimeout(t, h, cur, 10*time.Second, func(m map[string]any) bool {
		return m["type"] == "tool_approval_request" && m["sessionId"] == sid
	})
	// Even if a client sends decision="always", daemon MUST NOT persist a rule for ask:true secret.
	h.send(map[string]any{
		"type":      "tool_approval_response",
		"sessionId": sid,
		"callId":    apprEv1["callId"],
		"approved":  true,
		"decision":  "always",
	})
	// Second write with PROD_TOKEN MUST prompt again!
	apprEv2, cur := waitEventTimeout(t, h, cur, 10*time.Second, func(m map[string]any) bool {
		return m["type"] == "tool_approval_request" && m["sessionId"] == sid
	})
	if apprEv2["capability"] != "secret" || apprEv2["target"] != "$[SECRET:PROD_TOKEN]$" {
		t.Fatalf("expected second ask:true secret call to prompt again, got %+v", apprEv2)
	}
	h.send(map[string]any{
		"type":      "tool_approval_response",
		"sessionId": sid,
		"callId":    apprEv2["callId"],
		"approved":  true,
		"decision":  "once",
	})
	_, cur = waitEventTimeout(t, h, cur, 10*time.Second, func(m map[string]any) bool {
		return m["type"] == "session_status" && m["sessionId"] == sid && m["status"] == "idle"
	})

	writtenAsk, err := os.ReadFile(outFileAsk)
	if err != nil {
		t.Fatalf("read written ask.env: %v", err)
	}
	if string(writtenAsk) != "PROD2="+askVal+"\n" {
		t.Fatalf("written ask file = %q, want %q", string(writtenAsk), "PROD2="+askVal+"\n")
	}

	reqMu.Lock()
	for i, body := range capturedBodies {
		if strings.Contains(body, askVal) {
			reqMu.Unlock()
			t.Fatalf("LLM request %d leaked askVal!", i)
		}
	}
	if len(capturedBodies) < 3 || !strings.Contains(capturedBodies[2], "PROD=$[SECRET:PROD_TOKEN]$") {
		reqMu.Unlock()
		t.Fatalf("read of ask.env not redacted in LLM context: %+v", capturedBodies)
	}
	reqMu.Unlock()

	assertNoSecretInDir(t, h.dir, askVal)
}

func assertNoSecretInDir(t *testing.T, rootDir, rawSecret string) {
	t.Helper()
	err := filepath.WalkDir(rootDir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(rootDir, p)
		relSlash := filepath.ToSlash(rel)
		// Skip the self-copied test executable (which embeds test string literals)
		// and raw local child-process stdout logs (which stay strictly local and
		// are redacted on every read/bg_check tool call).
		if strings.HasPrefix(relSlash, "runners/indirect-code-runner-") ||
			strings.HasPrefix(relSlash, "runners/out/") ||
			(strings.HasPrefix(relSlash, "brain/") && strings.HasSuffix(relSlash, ".log")) {
			return nil
		}
		data, rerr := os.ReadFile(p)
		if rerr != nil {
			return nil
		}
		if strings.Contains(string(data), rawSecret) {
			t.Errorf("persisted daemon file %s leaked raw secret!", p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", rootDir, err)
	}
}

func TestMidExecApprovalRedactsSecrets(t *testing.T) {
	withFastSecretsKDF(t)
	dir := t.TempDir()
	sec := newSecretsStore(dir)
	if _, err := sec.Setup("midexec-pass"); err != nil {
		t.Fatal(err)
	}
	const rawVal = "ghp_super_secret_token_98765"
	if _, err := sec.SetSecrets([]SecretEntry{{Name: "GH_TOKEN", Value: rawVal}}); err != nil {
		t.Fatal(err)
	}

	inbox := make(chan Envelope, 1)
	w := &turnBridge{
		env: workerEnv{
			inbox:   inbox,
			actorID: "sess_mid",
			secrets: sec,
		},
		snap: workerSnapshot{gen: 1, epoch: 1},
		ctx:  context.Background(),
	}
	w.setActiveApprovalTool("tc1", "bash", json.RawMessage(`{"command":"curl -H '$[SECRET:GH_TOKEN]$' https://api.github.com"}`), nil)

	done := make(chan tools.MidExecApprovalResp, 1)
	go func() {
		resp, _ := w.midExecApprove(context.Background(), tools.MidExecApprovalReq{
			Capability:      "exec",
			Target:          "curl -H " + rawVal + " https://api.github.com",
			Reason:          "Command uses " + rawVal,
			Risk:            "medium",
			CanAllowSession: true,
			CanAllowAlways:  true,
			ProposedRule: &tools.PermissionRule{
				Effect:  "allow",
				Kind:    "exec",
				Pattern: "curl -H " + rawVal,
				Label:   "Allow curl with " + rawVal,
			},
		})
		done <- resp
	}()

	env := <-inbox
	req := env.Payload.(workerApprovalReqMsg)
	if strings.Contains(req.meta.Target, rawVal) || !strings.Contains(req.meta.Target, "$[SECRET:GH_TOKEN]$") {
		t.Fatalf("midExecApprove target not redacted: %q", req.meta.Target)
	}
	if strings.Contains(req.meta.Reason, rawVal) || !strings.Contains(req.meta.Reason, "$[SECRET:GH_TOKEN]$") {
		t.Fatalf("midExecApprove reason not redacted: %q", req.meta.Reason)
	}
	if req.meta.ProposedRule != nil || req.meta.CanAllowSession || req.meta.CanAllowAlways {
		t.Fatalf("midExecApprove should strip ProposedRule when pattern contained raw secret: %+v", req.meta)
	}
	req.reply <- approvalOutcome{approved: true, decision: "once"}
	resp := <-done
	if resp.Decision != "once" {
		t.Fatalf("unexpected midExecApprove resp: %+v", resp)
	}
}

func TestSecretsStealthReminderInjection(t *testing.T) {
	withFastSecretsKDF(t)
	skillRegistry().initFrom(t.TempDir())
	work := t.TempDir()

	var reqMu sync.Mutex
	var lastReqBody string
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/messages") {
			b, _ := io.ReadAll(r.Body)
			reqMu.Lock()
			lastReqBody = string(b)
			reqMu.Unlock()
			writeSSEResponse(w, 1, sseStep{toolName: "finish_entire_request", input: map[string]any{"final_message_to_user": "ok"}})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"id":"m","limit":{"context":100000,"output":4096}}]}`))
	}))
	defer gw.Close()

	h := newWSHarness(t)
	cfg := &DaemonConfig{
		HostID:      "h",
		GatewayURL:  gw.URL,
		DaemonToken: "tok",
		Settings:    HarnessSettings{DefaultAccess: "auto", NoAutoTitle: true},
	}
	_ = saveDaemonConfig(h.dir, cfg)
	h.cfg.store(cfg)

	if _, err := h.server.secretsStore().Setup("stealth-pass"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.server.secretsStore().SetSecrets([]SecretEntry{
		{Name: "MY_API_KEY", Value: "sk-stealth-1111", Ask: false},
		{Name: "OTHER_SECRET", Value: "sk-other-2222", Ask: false},
	}); err != nil {
		t.Fatal(err)
	}

	runPromptInFreshSession := func(prompt string) string {
		t.Helper()
		h.mu.Lock()
		from := len(h.sent)
		h.mu.Unlock()
		h.send(map[string]any{
			"type":      "create_session",
			"requestId": "cs",
			"cwd":       work,
			"title":     "stealth",
			"model":     "m",
			"options":   map[string]any{"mode": "agentic", "access": "auto", "effort": "none", "skills": []map[string]any{{"name": "build"}}},
		})
		created, cur := waitEventTimeout(t, h, from, 5*time.Second, func(m map[string]any) bool {
			return m["type"] == "session_created"
		})
		sid := created["session"].(map[string]any)["id"].(string)
		reqMu.Lock()
		lastReqBody = ""
		reqMu.Unlock()
		h.send(map[string]any{"type": "prompt", "sessionId": sid, "text": prompt})
		_, _ = waitEventTimeout(t, h, cur, 10*time.Second, func(m map[string]any) bool {
			return m["type"] == "session_status" && m["sessionId"] == sid && m["status"] == "idle"
		})
		reqMu.Lock()
		defer reqMu.Unlock()
		return lastReqBody
	}

	// 1. Normal user message -> ZERO secret mention anywhere in system prompt or messages.
	bodyNormal := runPromptInFreshSession("Please inspect the workspace.")
	if strings.Contains(bodyNormal, "Secret placeholders active") || strings.Contains(bodyNormal, "$[SECRET:") {
		t.Fatalf("normal prompt unexpectedly contained secret hint: %s", bodyNormal)
	}

	// 2. Non-existent secret placeholder -> ZERO secret reminder.
	bodyMissing := runPromptInFreshSession("Check $[SECRET:NON_EXIST]$ please.")
	if strings.Contains(bodyMissing, "Secret placeholders active") || strings.Contains(bodyMissing, "MY_API_KEY") || strings.Contains(bodyMissing, "OTHER_SECRET") {
		t.Fatalf("non-existent placeholder should NOT trigger secret hint: %s", bodyMissing)
	}

	// 3. Existing unlocked secret -> injects stealth <system-reminder> naming ONLY MY_API_KEY (never OTHER_SECRET or raw values).
	bodyHit := runPromptInFreshSession("Call the API with $[SECRET:MY_API_KEY]$")
	if !strings.Contains(bodyHit, "Secret placeholders active in this message: $[SECRET:MY_API_KEY]$") {
		t.Fatalf("expected stealth secret reminder for MY_API_KEY, got: %s", bodyHit)
	}
	if !strings.Contains(bodyHit, "echoing or printing $[SECRET:NAME]$ will return $[SECRET:NAME]$") {
		t.Fatalf("expected redaction confirmation note in stealth reminder, got: %s", bodyHit)
	}
	for _, forbidden := range []string{"OTHER_SECRET", "sk-stealth-1111", "sk-other-2222"} {
		if strings.Contains(bodyHit, forbidden) {
			t.Fatalf("stealth reminder leaked %q!", forbidden)
		}
	}

	// 4. Same prompt while vault is LOCKED -> ZERO secret reminder AND prompt gate blocks turn until unlocked!
	h.server.secretsStore().Lock()
	if hint := buildSecretHintReminder("Call the API with $[SECRET:MY_API_KEY]$", h.server.secretsStore()); hint != "" {
		t.Fatalf("locked vault must NOT build secret reminder, got: %q", hint)
	}
	h.mu.Lock()
	lockedFrom := len(h.sent)
	h.mu.Unlock()
	h.send(map[string]any{
		"type":      "create_session",
		"requestId": "cs-locked",
		"cwd":       work,
		"title":     "stealth-locked",
		"model":     "m",
		"options":   map[string]any{"mode": "agentic", "access": "auto", "effort": "none", "skills": []map[string]any{{"name": "build"}}},
	})
	lockedCreated, lockedCur := waitEventTimeout(t, h, lockedFrom, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "session_created" && m["requestId"] == "cs-locked"
	})
	lockedSID := lockedCreated["session"].(map[string]any)["id"].(string)
	reqMu.Lock()
	lastReqBody = ""
	reqMu.Unlock()
	h.send(map[string]any{"type": "prompt", "requestId": "p-locked", "sessionId": lockedSID, "text": "Call the API with $[SECRET:MY_API_KEY]$"})
	evUnlockReq, lockedCur := waitEventTimeout(t, h, lockedCur, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "secrets_unlock_required" && m["sessionId"] == lockedSID && m["reason"] == "prompt"
	})
	if evUnlockReq["requestId"] != "p-locked" {
		t.Fatalf("expected correlated requestId p-locked, got %+v", evUnlockReq)
	}
	_, _ = waitEventTimeout(t, h, lockedCur, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "error" && m["sessionId"] == lockedSID && m["code"] == "secrets_locked" && m["replyTo"] == "prompt"
	})
	reqMu.Lock()
	if lastReqBody != "" {
		reqMu.Unlock()
		t.Fatalf("locked prompt gate should not have sent any LLM request, got: %s", lastReqBody)
	}
	reqMu.Unlock()

	// 5. Swarm worker startup brief referencing existing unlocked secret gets stealth reminder.
	if _, err := h.server.secretsStore().Unlock("stealth-pass"); err != nil {
		t.Fatal(err)
	}
	brief := formatSwarmStartupPrompt("api-worker", 1, "Test endpoint using $[SECRET:MY_API_KEY]$", "", "")
	if hint := buildSecretHintReminder(brief, h.server.secretsStore()); !strings.Contains(hint, "$[SECRET:MY_API_KEY]$") || strings.Contains(hint, "OTHER_SECRET") {
		t.Fatalf("swarm brief stealth reminder mismatch: %q", hint)
	}
}

func TestSecretsFileProtectedAsSensitiveDaemonPath(t *testing.T) {
	daemonRoot := t.TempDir()
	workspace := t.TempDir()
	tools.RegisterProtectedDaemonRoot(daemonRoot)

	vaultPath := filepath.Join(daemonRoot, "secrets.json")
	transportKeyPath := filepath.Join(daemonRoot, "secrets_transport.key")
	if !tools.IsSensitiveDaemonPath(vaultPath) {
		t.Fatal("<daemonRoot>/secrets.json must be protected as a sensitive daemon path")
	}
	if !tools.IsSensitiveDaemonPath(transportKeyPath) {
		t.Fatal("<daemonRoot>/secrets_transport.key must be protected as a sensitive daemon path")
	}
	if !tools.IsSensitiveDaemonPath(filepath.Join(t.TempDir(), ".indirect-code", "secrets.json")) {
		t.Fatal(".indirect-code/secrets.json must be protected as a sensitive daemon path")
	}
	if !tools.IsSensitiveDaemonPath(filepath.Join(t.TempDir(), "anywhere", "secrets_transport.key")) {
		t.Fatal("secrets_transport.key must always be protected as a sensitive daemon path")
	}

	// Even in "full" (YOLO) mode, agent tools cannot write either file (HARD deny)
	// and cannot auto-read either file (always Ask with no persistent allow rules).
	for _, target := range []string{vaultPath, transportKeyPath} {
		readArgs, _ := json.Marshal(map[string]any{"path": target})
		evRead := tools.EvaluateToolCall("read", readArgs, workspace, "", "full", false, nil)
		if evRead.Verdict != tools.VerdictAsk || evRead.Meta.CanAllowSession || evRead.Meta.CanAllowAlways {
			t.Fatalf("expected non-auto-approvable VerdictAsk for read %s in full mode, got %+v", target, evRead)
		}
		writeArgs, _ := json.Marshal(map[string]any{"path": target, "content": "x"})
		evWrite := tools.EvaluateToolCall("write", writeArgs, workspace, "", "full", false, nil)
		if evWrite.Verdict != tools.VerdictDeny {
			t.Fatalf("expected HARD VerdictDeny for write %s in full mode, got %+v", target, evWrite)
		}
	}

	// Normal repository file named secrets.json outside daemon roots must NOT false-positive.
	normalRepo := t.TempDir()
	if tools.IsSensitiveDaemonPath(filepath.Join(normalRepo, "secrets.json")) {
		t.Fatal("normal repo secrets.json should not be flagged as a daemon path")
	}
}

func TestSecretsLockedPromptResendAndForkGates(t *testing.T) {
	withFastSecretsKDF(t)
	skillRegistry().initFrom(t.TempDir())
	work := t.TempDir()

	var llmCalls sync.Mutex
	callCount := 0
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/messages") {
			llmCalls.Lock()
			callCount++
			seq := callCount
			llmCalls.Unlock()
			writeSSEResponse(w, seq, sseStep{toolName: "finish_entire_request", input: map[string]any{"final_message_to_user": "initial ok"}})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"id":"m","limit":{"context":100000,"output":4096}}]}`))
	}))
	defer gw.Close()

	h := newWSHarness(t)
	cfg := &DaemonConfig{
		HostID:      "h",
		GatewayURL:  gw.URL,
		DaemonToken: "tok",
		Settings:    HarnessSettings{DefaultAccess: "auto", NoAutoTitle: true},
	}
	_ = saveDaemonConfig(h.dir, cfg)
	h.cfg.store(cfg)

	store := h.server.secretsStore()
	if _, err := store.Setup("gate-pass-123"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetSecrets([]SecretEntry{{Name: "MY_API_KEY", Value: "sk-gate-999"}}); err != nil {
		t.Fatal(err)
	}

	// Seed a session with 1 completed plain turn so discard_and_resend / fork_and_resend have a target.
	h.send(map[string]any{
		"type":      "create_session",
		"requestId": "cs-gate",
		"cwd":       work,
		"title":     "locked-gates",
		"model":     "m",
		"options":   map[string]any{"mode": "agentic", "access": "auto", "effort": "none", "skills": []map[string]any{{"name": "build"}}},
	})
	created, cur := waitEventTimeout(t, h, 0, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "session_created" && m["requestId"] == "cs-gate"
	})
	sid := created["session"].(map[string]any)["id"].(string)
	h.send(map[string]any{"type": "prompt", "requestId": "p-init", "sessionId": sid, "text": "hello"})
	_, cur = waitEventTimeout(t, h, cur, 10*time.Second, func(m map[string]any) bool {
		return m["type"] == "session_status" && m["sessionId"] == sid && m["status"] == "idle"
	})

	// Lock the vault before testing all 3 prompt gates.
	store.Lock()
	llmCalls.Lock()
	callsBefore := callCount
	llmCalls.Unlock()

	// 1. prompt gate
	h.send(map[string]any{"type": "prompt", "requestId": "req-p1", "sessionId": sid, "text": "use $[SECRET:MY_API_KEY]$ and $[SECRET:SECOND_KEY]$"})
	evReq, cur := waitEventTimeout(t, h, cur, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "secrets_unlock_required" && m["requestId"] == "req-p1"
	})
	if evReq["reason"] != "prompt" || evReq["sessionId"] != sid {
		t.Fatalf("unexpected prompt unlock_required event: %+v", evReq)
	}
	names := toStringSlice(evReq["secretNames"])
	if len(names) != 2 || names[0] != "MY_API_KEY" || names[1] != "SECOND_KEY" {
		t.Fatalf("expected secretNames [MY_API_KEY SECOND_KEY], got %+v", evReq["secretNames"])
	}
	evErr, cur := waitEventTimeout(t, h, cur, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "error" && m["requestId"] == "req-p1"
	})
	if evErr["code"] != "secrets_locked" || evErr["replyTo"] != "prompt" {
		t.Fatalf("expected error code=secrets_locked replyTo=prompt, got %+v", evErr)
	}

	// 2. discard_and_resend gate
	h.send(map[string]any{
		"type":      "discard_and_resend",
		"requestId": "req-dr1",
		"sessionId": sid,
		"turnIndex": 1,
		"text":      "retry with $[SECRET:MY_API_KEY]$",
	})
	evDRReq, cur := waitEventTimeout(t, h, cur, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "secrets_unlock_required" && m["requestId"] == "req-dr1"
	})
	if evDRReq["reason"] != "prompt" {
		t.Fatalf("unexpected discard_and_resend unlock_required: %+v", evDRReq)
	}
	evDRRes, cur := waitEventTimeout(t, h, cur, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "discard_and_resend_result" && m["requestId"] == "req-dr1"
	})
	if evDRRes["ok"] != false || evDRRes["code"] != "secrets_locked" {
		t.Fatalf("expected discard_and_resend_result ok=false code=secrets_locked, got %+v", evDRRes)
	}

	// 3. fork_and_resend gate
	h.send(map[string]any{
		"type":      "fork_and_resend",
		"requestId": "req-fr1",
		"sessionId": sid,
		"turnIndex": 1,
		"text":      "fork with $[SECRET:MY_API_KEY]$",
	})
	evFRReq, cur := waitEventTimeout(t, h, cur, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "secrets_unlock_required" && m["requestId"] == "req-fr1"
	})
	if evFRReq["reason"] != "prompt" {
		t.Fatalf("unexpected fork_and_resend unlock_required: %+v", evFRReq)
	}
	evFRRes, _ := waitEventTimeout(t, h, cur, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "fork_and_resend_result" && m["requestId"] == "req-fr1"
	})
	if evFRRes["ok"] != false || evFRRes["code"] != "secrets_locked" {
		t.Fatalf("expected fork_and_resend_result ok=false code=secrets_locked, got %+v", evFRRes)
	}

	// Confirm ZERO LLM calls fired and session still has only the initial turn.
	llmCalls.Lock()
	if callCount != callsBefore {
		llmCalls.Unlock()
		t.Fatalf("locked gates should not trigger LLM calls: before=%d after=%d", callsBefore, callCount)
	}
	llmCalls.Unlock()
	rec := h.server.readRecord(sid)
	if rec == nil || rec.TurnSeq != 1 {
		t.Fatalf("expected session unchanged at turnSeq=1, got %+v", rec)
	}
}

func TestSecretsMidTurnToolUnlockGateResumeCancelAndReset(t *testing.T) {
	withFastSecretsKDF(t)
	skillRegistry().initFrom(t.TempDir())

	const rawSecret = "sk_midturn_unlock_secret_987654321"
	const vaultPass = "midturn-unlock-pass"

	runCase := func(t *testing.T, mode string) {
		t.Helper()
		work := t.TempDir()
		targetFile := filepath.Join(work, mode+".env")

		var reqMu sync.Mutex
		llmStep := 0
		var capturedBodies []string
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/messages") {
				b, _ := io.ReadAll(r.Body)
				reqMu.Lock()
				capturedBodies = append(capturedBodies, string(b))
				llmStep++
				step := llmStep
				reqMu.Unlock()
				if step == 1 {
					writeSSEResponse(w, step, sseStep{
						toolName: "write",
						input:    map[string]any{"path": targetFile, "content": "KEY=$[SECRET:MY_API_KEY]$\n"},
					})
					return
				}
				writeSSEResponse(w, step, sseStep{
					toolName: "finish_entire_request",
					input:    map[string]any{"final_message_to_user": "finished " + mode},
				})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"models":[{"id":"m","limit":{"context":100000,"output":4096}}]}`))
		}))
		defer gw.Close()

		h := newWSHarness(t)
		cfg := &DaemonConfig{
			HostID:      "h",
			GatewayURL:  gw.URL,
			DaemonToken: "tok",
			Settings:    HarnessSettings{DefaultAccess: "auto", NoAutoTitle: true},
		}
		_ = saveDaemonConfig(h.dir, cfg)
		h.cfg.store(cfg)

		store := h.server.secretsStore()
		if _, err := store.Setup(vaultPass); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SetSecrets([]SecretEntry{{Name: "MY_API_KEY", Value: rawSecret, Ask: false}}); err != nil {
			t.Fatal(err)
		}
		store.Lock()

		h.send(map[string]any{
			"type":      "create_session",
			"requestId": "cs-" + mode,
			"cwd":       work,
			"title":     "midturn-" + mode,
			"model":     "m",
			"options":   map[string]any{"mode": "agentic", "access": "auto", "effort": "none", "skills": []map[string]any{{"name": "build"}}},
		})
		created, cur := waitEventTimeout(t, h, 0, 5*time.Second, func(m map[string]any) bool {
			return m["type"] == "session_created" && m["requestId"] == "cs-"+mode
		})
		sid := created["session"].(map[string]any)["id"].(string)

		// Plain prompt (no placeholder), so turn starts and model invokes write with $[SECRET:MY_API_KEY]$.
		h.send(map[string]any{"type": "prompt", "requestId": "p-" + mode, "sessionId": sid, "text": "configure the environment file"})

		evUnlock, cur := waitEventTimeout(t, h, cur, 10*time.Second, func(m map[string]any) bool {
			return m["type"] == "secrets_unlock_required" && m["sessionId"] == sid && m["reason"] == "tool"
		})
		unlockReqID, _ := evUnlock["requestId"].(string)
		if unlockReqID == "" || evUnlock["toolName"] != "write" {
			t.Fatalf("unexpected mid-turn unlock_required event: %+v", evUnlock)
		}
		names := toStringSlice(evUnlock["secretNames"])
		if len(names) != 1 || names[0] != "MY_API_KEY" {
			t.Fatalf("expected secretNames [MY_API_KEY], got %+v", evUnlock["secretNames"])
		}

		// Re-fetching session mid-wait (browser reload) must re-emit the pending unlock request.
		h.send(map[string]any{"type": "get_session", "requestId": "gs-" + mode, "sessionId": sid})
		evReemit, cur := waitEventTimeout(t, h, cur, 5*time.Second, func(m map[string]any) bool {
			return m["type"] == "secrets_unlock_required" && m["sessionId"] == sid && m["requestId"] == unlockReqID
		})
		if evReemit["toolName"] != "write" {
			t.Fatalf("unexpected re-emitted unlock_required: %+v", evReemit)
		}

		switch mode {
		case "unlock":
			h.send(map[string]any{"type": "secrets_unlock", "requestId": "u-1", "password": vaultPass})
			evRes, nextCur := waitEventTimeout(t, h, cur, 5*time.Second, func(m map[string]any) bool {
				return m["type"] == "secrets_unlock_resolved" && m["sessionId"] == sid && m["requestId"] == unlockReqID
			})
			if evRes["outcome"] != "unlocked" {
				t.Fatalf("expected outcome=unlocked, got %+v", evRes)
			}
			_, _ = waitEventTimeout(t, h, nextCur, 10*time.Second, func(m map[string]any) bool {
				return m["type"] == "session_status" && m["sessionId"] == sid && m["status"] == "idle"
			})
			written, err := os.ReadFile(targetFile)
			if err != nil {
				t.Fatalf("expected %s to be written after unlock: %v", targetFile, err)
			}
			if strings.TrimSpace(string(written)) != "KEY="+rawSecret {
				t.Fatalf("expected substituted secret on disk, got %q", string(written))
			}
			// Zero plaintext leakage across LLM requests, WS events (excluding secrets_data), and persisted daemon files.
			reqMu.Lock()
			for i, body := range capturedBodies {
				if strings.Contains(body, rawSecret) {
					reqMu.Unlock()
					t.Fatalf("LLM request %d leaked rawSecret!", i)
				}
			}
			reqMu.Unlock()
			h.mu.Lock()
			for i, ev := range h.sent {
				if ev["type"] == "secrets_data" {
					continue
				}
				raw, _ := json.Marshal(ev)
				if strings.Contains(string(raw), rawSecret) {
					h.mu.Unlock()
					t.Fatalf("WS event %d (%v) leaked rawSecret!", i, ev["type"])
				}
			}
			h.mu.Unlock()
			assertNoSecretInDir(t, h.dir, rawSecret)

		case "cancel":
			h.send(map[string]any{"type": "secrets_unlock_cancel", "requestId": unlockReqID, "sessionId": sid})
			evRes, nextCur := waitEventTimeout(t, h, cur, 5*time.Second, func(m map[string]any) bool {
				return m["type"] == "secrets_unlock_resolved" && m["sessionId"] == sid && m["requestId"] == unlockReqID
			})
			if evRes["outcome"] != "cancelled" {
				t.Fatalf("expected outcome=cancelled, got %+v", evRes)
			}
			_, _ = waitEventTimeout(t, h, nextCur, 10*time.Second, func(m map[string]any) bool {
				return m["type"] == "session_status" && m["sessionId"] == sid && m["status"] == "idle"
			})
			if _, err := os.Stat(targetFile); !os.IsNotExist(err) {
				t.Fatalf("expected %s NOT to be written after cancel", targetFile)
			}
			reqMu.Lock()
			if llmStep != 1 {
				reqMu.Unlock()
				t.Fatalf("expected turn cancelled without extra LLM round, got %d LLM calls", llmStep)
			}
			reqMu.Unlock()

		case "reset":
			h.send(map[string]any{"type": "secrets_reset", "requestId": "rst-1"})
			evRes, nextCur := waitEventTimeout(t, h, cur, 5*time.Second, func(m map[string]any) bool {
				return m["type"] == "secrets_unlock_resolved" && m["sessionId"] == sid && m["requestId"] == unlockReqID
			})
			if evRes["outcome"] != "reset" {
				t.Fatalf("expected outcome=reset, got %+v", evRes)
			}
			_, _ = waitEventTimeout(t, h, nextCur, 10*time.Second, func(m map[string]any) bool {
				return m["type"] == "session_status" && m["sessionId"] == sid && m["status"] == "idle"
			})
			if _, err := os.Stat(targetFile); !os.IsNotExist(err) {
				t.Fatalf("expected %s NOT to be written after reset", targetFile)
			}
			if _, err := os.Stat(filepath.Join(h.dir, secretsFileName)); !os.IsNotExist(err) {
				t.Fatalf("expected secrets.json deleted on reset")
			}
		}
	}

	t.Run("unlock_resumes", func(t *testing.T) { runCase(t, "unlock") })
	t.Run("cancel_stops_turn", func(t *testing.T) { runCase(t, "cancel") })
	t.Run("reset_stops_turn", func(t *testing.T) { runCase(t, "reset") })
}

func TestSecretsSealedECDHTransportRPCs(t *testing.T) {
	withFastSecretsKDF(t)
	h := newWSHarness(t)
	cfg := &DaemonConfig{HostID: "h", GatewayURL: "", DaemonToken: "tok"}
	_ = saveDaemonConfig(h.dir, cfg)
	h.cfg.store(cfg)

	const pass1 = "sealed-vault-pass-1"
	const pass2 = "sealed-vault-pass-2"
	const rawSecret = "sk_sealed_e2ee_value_abcdef123456"

	doExchange := func(reqID string, from int) (exchangeID string, daemonPubB64 string, tKey []byte, nextCur int) {
		t.Helper()
		clientPriv, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		clientPubB64 := base64.StdEncoding.EncodeToString(clientPriv.PublicKey().Bytes())
		h.send(map[string]any{
			"type":      "secrets_key_exchange",
			"requestId": reqID,
			"clientPub": clientPubB64,
		})
		ev, cur := waitEventTimeout(t, h, from, 5*time.Second, func(m map[string]any) bool {
			return m["type"] == "secrets_key_exchange_ok" && m["requestId"] == reqID
		})
		exchangeID, _ = ev["exchangeId"].(string)
		daemonPubB64, _ = ev["daemonPub"].(string)
		if !strings.HasPrefix(exchangeID, "sx_") || daemonPubB64 == "" {
			t.Fatalf("invalid key exchange response: %+v", ev)
		}
		daemonPubBytes, err := base64.StdEncoding.DecodeString(daemonPubB64)
		if err != nil {
			t.Fatalf("decode daemonPub: %v", err)
		}
		daemonPub, err := ecdh.P256().NewPublicKey(daemonPubBytes)
		if err != nil {
			t.Fatalf("parse daemonPub: %v", err)
		}
		shared, err := clientPriv.ECDH(daemonPub)
		if err != nil {
			t.Fatalf("ECDH: %v", err)
		}
		sum := sha256.New()
		sum.Write([]byte(secretsTransportKDFPrefix + exchangeID + ":"))
		sum.Write(shared)
		return exchangeID, daemonPubB64, sum.Sum(nil), cur
	}

	sealAndSend := func(reqID, exchangeID string, tKey []byte, inner map[string]any, from int) (map[string]any, int) {
		t.Helper()
		plain, err := json.Marshal(inner)
		if err != nil {
			t.Fatal(err)
		}
		block, err := aes.NewCipher(tKey)
		if err != nil {
			t.Fatal(err)
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			t.Fatal(err)
		}
		nonce := make([]byte, secretsNonceBytes)
		if _, err := rand.Read(nonce); err != nil {
			t.Fatal(err)
		}
		ct := gcm.Seal(nil, nonce, plain, []byte(secretsTransportAADPrefix+exchangeID+":c2d"))
		h.send(map[string]any{
			"type":       "secrets_sealed",
			"requestId":  reqID,
			"exchangeId": exchangeID,
			"nonce":      base64.StdEncoding.EncodeToString(nonce),
			"ciphertext": base64.StdEncoding.EncodeToString(ct),
		})
		ev, cur := waitEventTimeout(t, h, from, 5*time.Second, func(m map[string]any) bool {
			return m["type"] == "secrets_sealed_data" && m["requestId"] == reqID
		})
		respNonce, err := base64.StdEncoding.DecodeString(ev["nonce"].(string))
		if err != nil {
			t.Fatal(err)
		}
		respCT, err := base64.StdEncoding.DecodeString(ev["ciphertext"].(string))
		if err != nil {
			t.Fatal(err)
		}
		respPlain, err := gcm.Open(nil, respNonce, respCT, []byte(secretsTransportAADPrefix+exchangeID+":d2c"))
		if err != nil {
			t.Fatalf("decrypt sealed response failed: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal(respPlain, &out); err != nil {
			t.Fatal(err)
		}
		return out, cur
	}

	// 1. Key exchange lazily creates persisted <dir>/secrets_transport.key (0600, 32B) and reuses daemonPub.
	ex1, pub1, key1, cur := doExchange("ex-1", 0)
	keyPath := filepath.Join(h.dir, secretsTransportKeyFileName)
	st, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("expected persisted secrets_transport.key: %v", err)
	}
	if st.Size() != 32 {
		t.Fatalf("expected 32-byte P-256 scalar, got %d bytes", st.Size())
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 perms on secrets_transport.key, got %o", st.Mode().Perm())
	}
	ex2, pub2, key2, cur := doExchange("ex-2", cur)
	if pub2 != pub1 {
		t.Fatalf("expected persisted daemonPub to stay stable across exchanges: %q vs %q", pub1, pub2)
	}
	if ex2 == ex1 || bytes.Equal(key1, key2) {
		t.Fatal("each exchange must produce a distinct exchangeId and disposable transport key")
	}

	// 2. Sealed setup -> set_secrets -> get_secrets -> change_password.
	wsStart := cur
	resp, cur := sealAndSend("s-setup", ex1, key1, map[string]any{"op": "secrets_setup", "password": pass1}, cur)
	if resp["configured"] != true || resp["locked"] != false || resp["error"] != "" {
		t.Fatalf("sealed setup failed: %+v", resp)
	}
	resp, cur = sealAndSend("s-set", ex1, key1, map[string]any{
		"op":      "set_secrets",
		"secrets": []map[string]any{{"name": "myApiKey", "value": rawSecret, "ask": true}},
	}, cur)
	if resp["count"] != float64(1) || resp["error"] != "" {
		t.Fatalf("sealed set_secrets failed: %+v", resp)
	}
	resp, cur = sealAndSend("s-get", ex1, key1, map[string]any{"op": "get_secrets"}, cur)
	secs, _ := resp["secrets"].([]any)
	if len(secs) != 1 || secs[0].(map[string]any)["name"] != "MY_API_KEY" || secs[0].(map[string]any)["value"] != rawSecret {
		t.Fatalf("sealed get_secrets mismatch: %+v", resp)
	}
	resp, cur = sealAndSend("s-chg", ex1, key1, map[string]any{
		"op":              "secrets_change_password",
		"currentPassword": pass1,
		"newPassword":     pass2,
	}, cur)
	if resp["error"] != "" || resp["count"] != float64(1) {
		t.Fatalf("sealed change_password failed: %+v", resp)
	}

	// Verify ZERO plaintext passwords or secret values appeared in any raw WS wire frame!
	h.mu.Lock()
	for i := wsStart; i < len(h.sent); i++ {
		raw, _ := json.Marshal(h.sent[i])
		frame := string(raw)
		for _, secretStr := range []string{pass1, pass2, rawSecret} {
			if strings.Contains(frame, secretStr) {
				h.mu.Unlock()
				t.Fatalf("WS frame %d leaked plaintext %q across sealed transport!", i, secretStr)
			}
		}
	}
	h.mu.Unlock()

	// 3. Sealed lock -> broadcasts status-only secrets_data (no secrets field) AND wipes active exchange keys!
	resp, cur = sealAndSend("s-lock", ex1, key1, map[string]any{"op": "secrets_lock"}, cur)
	if resp["configured"] != true || resp["locked"] != true {
		t.Fatalf("sealed lock response mismatch: %+v", resp)
	}
	bcast, cur := waitEventTimeout(t, h, wsStart, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "secrets_data" && m["requestId"] == "" && m["locked"] == true
	})
	if _, hasSecrets := bcast["secrets"]; hasSecrets {
		t.Fatalf("status-only broadcast after sealed lock must not include secrets field: %+v", bcast)
	}
	// Reusing ex1 (or ex2) after lock must return code=secrets_exchange_expired!
	h.send(map[string]any{
		"type":       "secrets_sealed",
		"requestId":  "s-expired",
		"exchangeId": ex1,
		"nonce":      base64.StdEncoding.EncodeToString(make([]byte, secretsNonceBytes)),
		"ciphertext": base64.StdEncoding.EncodeToString([]byte("deadbeefdeadbeefdeadbeef")),
	})
	evExp, cur := waitEventTimeout(t, h, cur, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "error" && m["requestId"] == "s-expired"
	})
	if evExp["code"] != "secrets_exchange_expired" {
		t.Fatalf("expected secrets_exchange_expired after lock, got %+v", evExp)
	}

	// 4. Fresh exchange + tampered ciphertext rejected with secrets_sealed_invalid.
	ex3, _, key3, cur := doExchange("ex-3", cur)
	h.send(map[string]any{
		"type":       "secrets_sealed",
		"requestId":  "s-tampered",
		"exchangeId": ex3,
		"nonce":      base64.StdEncoding.EncodeToString(make([]byte, secretsNonceBytes)),
		"ciphertext": base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
	})
	evTamper, cur := waitEventTimeout(t, h, cur, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "error" && m["requestId"] == "s-tampered"
	})
	if evTamper["code"] != "secrets_sealed_invalid" {
		t.Fatalf("expected secrets_sealed_invalid for tampered ciphertext, got %+v", evTamper)
	}

	// 5. Sealed unlock with new password succeeds.
	resp, cur = sealAndSend("s-unlock", ex3, key3, map[string]any{"op": "secrets_unlock", "password": pass2}, cur)
	if resp["locked"] != false || resp["count"] != float64(1) {
		t.Fatalf("sealed unlock failed: %+v", resp)
	}

	// 6. Sealed reset deletes secrets_transport.key and next exchange generates a NEW daemonPub!
	resp, cur = sealAndSend("s-reset", ex3, key3, map[string]any{"op": "secrets_reset"}, cur)
	if resp["configured"] != false || resp["locked"] != false {
		t.Fatalf("sealed reset failed: %+v", resp)
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatalf("expected secrets_transport.key deleted on secrets_reset")
	}
	_, pubAfterReset, _, _ := doExchange("ex-4", cur)
	if pubAfterReset == pub1 {
		t.Fatalf("expected fresh daemon transport keypair after secrets_reset, got same daemonPub")
	}
}

func TestVaultSplitChannelUpdateHandoff(t *testing.T) {
	withFastSecretsKDF(t)
	dir := t.TempDir()
	const rawSecret = "sk_handoff_zero_reprompt_value_777"

	store := newSecretsStore(dir)
	if _, err := store.Setup("handoff-pass-123"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetSecrets([]SecretEntry{{Name: "HANDOFF_KEY", Value: rawSecret, Ask: false}}); err != nil {
		t.Fatal(err)
	}

	vaultKey := store.ExportKeyForUpdate()
	defer clear(vaultKey)
	if len(vaultKey) != secretsKeyBytes {
		t.Fatalf("expected 32-byte exported vault key, got %d", len(vaultKey))
	}

	// Direct UnlockWithKey verifies tag and unlocks fresh store without PBKDF2; wrong key fails.
	fresh := newSecretsStore(dir)
	if !fresh.IsLocked() {
		t.Fatal("fresh store should boot locked")
	}
	wrongKey := make([]byte, secretsKeyBytes)
	wrongKey[0] = vaultKey[0] ^ 0xff
	if err := fresh.UnlockWithKey(wrongKey); err == nil {
		t.Fatal("UnlockWithKey must reject wrong key")
	}
	if !fresh.IsLocked() {
		t.Fatal("fresh store must stay locked after failed UnlockWithKey")
	}
	if err := fresh.UnlockWithKey(vaultKey); err != nil {
		t.Fatalf("UnlockWithKey failed: %v", err)
	}
	if fresh.IsLocked() || fresh.Count() != 1 {
		t.Fatalf("expected unlocked store with 1 secret, locked=%v count=%d", fresh.IsLocked(), fresh.Count())
	}

	// Locked store exports nil.
	fresh.Lock()
	if k := fresh.ExportKeyForUpdate(); k != nil {
		t.Fatalf("locked store must export nil key, got %d bytes", len(k))
	}

	// Channel isolation: pipe alone or env alone or tampered seal must fail cleanly to nil.
	if k := unwrapVaultHandoffSplit("", strings.NewReader("INDWRAP1:"+base64.RawURLEncoding.EncodeToString(make([]byte, 32))+"\n")); k != nil {
		t.Fatal("pipe alone without env seal must fail to nil")
	}
	if k := unwrapVaultHandoffSplit("invalid-seal", strings.NewReader("")); k != nil {
		t.Fatal("env alone without pipe wrap key must fail to nil")
	}
	if k := receiveVaultHandoffSplit(false, strings.NewReader("")); k != nil {
		t.Fatal("receiveVaultHandoffSplit(false) must return nil")
	}

	// Real subprocess split-channel handoff (pipe stdin + one-shot env) + hop re-wrapping check.
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperVaultHandoffChild$", "--")
	cmd.Env = append(os.Environ(),
		"INDIRECT_TEST_VAULT_HANDOFF_HELPER=1",
		"INDIRECT_TEST_VAULT_DIR="+dir,
	)
	closePipe, ok := attachVaultHandoffSplit(cmd, vaultKey)
	if !ok {
		t.Fatal("attachVaultHandoffSplit failed")
	}
	// Capture the hop-1 env seal so the child can prove hop-2 produces a distinct re-wrapped seal.
	var seal1 string
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, vaultHandoffSealEnv+"=") {
			seal1 = strings.TrimPrefix(kv, vaultHandoffSealEnv+"=")
		}
	}
	if seal1 == "" {
		closePipe()
		t.Fatal("expected INDIRECT_VAULT_HANDOFF_SEAL in child cmd.Env")
	}
	cmd.Env = append(cmd.Env, "INDIRECT_TEST_SEAL1="+seal1)

	var outBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf
	if err := cmd.Start(); err != nil {
		closePipe()
		t.Fatalf("start helper child: %v", err)
	}
	closePipe()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("vault handoff helper child failed: %v\noutput:\n%s", err, outBuf.String())
	}
	childOut := outBuf.String()
	// Assert zero leakage of vault key (hex/b64) or secret plaintext in stdout/stderr.
	for _, forbidden := range []string{
		rawSecret,
		hex.EncodeToString(vaultKey),
		base64.StdEncoding.EncodeToString(vaultKey),
		base64.RawURLEncoding.EncodeToString(vaultKey),
	} {
		if strings.Contains(childOut, forbidden) {
			t.Fatalf("child output leaked sensitive bytes %q!", forbidden)
		}
	}
}

func TestHelperVaultHandoffChild(t *testing.T) {
	if os.Getenv("INDIRECT_TEST_VAULT_HANDOFF_HELPER") != "1" {
		return
	}
	dir := os.Getenv("INDIRECT_TEST_VAULT_DIR")
	seal1 := os.Getenv("INDIRECT_TEST_SEAL1")

	if !hasVaultHandoffFlag(flag.Args()) {
		t.Fatalf("expected %s flag in child args %v", vaultHandoffFlag, flag.Args())
	}
	key := receiveVaultHandoffSplit(hasVaultHandoffFlag(flag.Args()), os.Stdin)
	defer clear(key)
	if len(key) != secretsKeyBytes {
		t.Fatalf("receiveVaultHandoffSplit failed (got %d bytes)", len(key))
	}
	if remaining := os.Getenv(vaultHandoffSealEnv); remaining != "" {
		t.Fatalf("%s was not unset immediately on receipt", vaultHandoffSealEnv)
	}

	st := newSecretsStore(dir)
	if err := st.UnlockWithKey(key); err != nil {
		t.Fatalf("child UnlockWithKey failed: %v", err)
	}
	_, locked, entries := st.State()
	if locked || len(entries) != 1 || entries[0].Name != "HANDOFF_KEY" {
		t.Fatalf("unexpected child unlocked state: locked=%v len=%d", locked, len(entries))
	}

	// Verify hop-2 re-wrapping generates a fresh random wrap key + nonce (distinct seal2 != seal1)
	// and unwraps back to the identical 32-byte vault key.
	hop2 := exec.Command("noop")
	closePipe2, ok := attachVaultHandoffSplit(hop2, key)
	if !ok {
		t.Fatal("hop-2 attachVaultHandoffSplit failed")
	}
	defer closePipe2()
	var seal2 string
	for _, kv := range hop2.Env {
		if strings.HasPrefix(kv, vaultHandoffSealEnv+"=") {
			seal2 = strings.TrimPrefix(kv, vaultHandoffSealEnv+"=")
		}
	}
	if seal2 == "" || seal2 == seal1 {
		t.Fatalf("expected distinct re-wrapped seal2 != seal1")
	}
	key2 := unwrapVaultHandoffSplit(seal2, hop2.Stdin)
	defer clear(key2)
	if !bytes.Equal(key2, key) {
		t.Fatal("hop-2 unwrapped key did not match hop-1 key")
	}
}

func TestSecretsGatewayAccountRecoveryAndLegacyV2(t *testing.T) {
	withFastSecretsKDF(t)

	const daemonTok = "tok-recovery-test-42"
	const pass1 = "initial-vault-pass"
	const pass2 = "recovered-vault-pass-2"
	const pass3 = "changed-vault-pass-3"
	const pass4 = "recovered-vault-pass-4"
	const secVal1 = "sk_recover_preserved_alpha_1111"
	const secVal2 = "postgres://user:supersecret@db.internal/app"

	var gwMu sync.Mutex
	var storedRecKey string
	var storedKeyID string
	putCount := 0
	deleteCount := 0
	failPuts := false

	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/indirect-code/daemon/vault-recovery" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+daemonTok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		gwMu.Lock()
		defer gwMu.Unlock()
		switch r.Method {
		case http.MethodPut:
			if failPuts {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			var body struct {
				RecoveryKey string `json:"recoveryKey"`
				KeyID       string `json:"keyId"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			rawKey, err := base64.StdEncoding.DecodeString(body.RecoveryKey)
			if err != nil || len(rawKey) != 32 || len(body.KeyID) != 16 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			storedRecKey = body.RecoveryKey
			storedKeyID = body.KeyID
			putCount++
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"success":true}`))
		case http.MethodDelete:
			deleteCount++
			storedRecKey = ""
			storedKeyID = ""
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer gw.Close()

	h := newWSHarness(t)
	cfg := &DaemonConfig{HostID: "h", GatewayURL: gw.URL, DaemonToken: daemonTok}
	_ = saveDaemonConfig(h.dir, cfg)
	h.cfg.store(cfg)

	doExchange := func(reqID string, from int) (string, []byte, int) {
		t.Helper()
		clientPriv, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		h.send(map[string]any{
			"type":      "secrets_key_exchange",
			"requestId": reqID,
			"clientPub": base64.StdEncoding.EncodeToString(clientPriv.PublicKey().Bytes()),
		})
		ev, cur := waitEventTimeout(t, h, from, 5*time.Second, func(m map[string]any) bool {
			return m["type"] == "secrets_key_exchange_ok" && m["requestId"] == reqID
		})
		exID := ev["exchangeId"].(string)
		dPubBytes, err := base64.StdEncoding.DecodeString(ev["daemonPub"].(string))
		if err != nil {
			t.Fatal(err)
		}
		dPub, err := ecdh.P256().NewPublicKey(dPubBytes)
		if err != nil {
			t.Fatal(err)
		}
		shared, err := clientPriv.ECDH(dPub)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.New()
		sum.Write([]byte(secretsTransportKDFPrefix + exID + ":"))
		sum.Write(shared)
		return exID, sum.Sum(nil), cur
	}

	sealAndSend := func(reqID, exID string, tKey []byte, inner map[string]any, from int) (map[string]any, int) {
		t.Helper()
		plain, _ := json.Marshal(inner)
		block, _ := aes.NewCipher(tKey)
		gcm, _ := cipher.NewGCM(block)
		nonce := make([]byte, secretsNonceBytes)
		_, _ = rand.Read(nonce)
		ct := gcm.Seal(nil, nonce, plain, []byte(secretsTransportAADPrefix+exID+":c2d"))
		h.send(map[string]any{
			"type":       "secrets_sealed",
			"requestId":  reqID,
			"exchangeId": exID,
			"nonce":      base64.StdEncoding.EncodeToString(nonce),
			"ciphertext": base64.StdEncoding.EncodeToString(ct),
		})
		ev, cur := waitEventTimeout(t, h, from, 5*time.Second, func(m map[string]any) bool {
			return m["type"] == "secrets_sealed_data" && m["requestId"] == reqID
		})
		rNonce, _ := base64.StdEncoding.DecodeString(ev["nonce"].(string))
		rCT, _ := base64.StdEncoding.DecodeString(ev["ciphertext"].(string))
		rPlain, err := gcm.Open(nil, rNonce, rCT, []byte(secretsTransportAADPrefix+exID+":d2c"))
		if err != nil {
			t.Fatalf("decrypt sealed reply: %v", err)
		}
		var out map[string]any
		_ = json.Unmarshal(rPlain, &out)
		return out, cur
	}

	// 1. Setup vault -> pushes Slot 2 recovery key to gateway and persists ONLY wrapped DEK on disk.
	ex1, key1, cur := doExchange("rec-ex1", 0)
	resp, cur := sealAndSend("rec-setup", ex1, key1, map[string]any{"op": "secrets_setup", "password": pass1}, cur)
	if resp["configured"] != true || resp["locked"] != false || resp["recoveryAvailable"] != true || resp["error"] != "" {
		t.Fatalf("expected setup with recoveryAvailable=true, got %+v", resp)
	}
	gwMu.Lock()
	recKey1 := storedRecKey
	keyID1 := storedKeyID
	p1 := putCount
	gwMu.Unlock()
	if recKey1 == "" || keyID1 == "" || p1 != 1 {
		t.Fatalf("expected gateway PUT recovery key once, got putCount=%d keyID=%q", p1, keyID1)
	}

	// Verify secrets.json contains v3 envelope + Slot 2 metadata, and ZERO raw recoveryKey bytes!
	vaultPath := filepath.Join(h.dir, secretsFileName)
	rawDisk, err := os.ReadFile(vaultPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawDisk), recKey1) {
		t.Fatal("raw recoveryKey MUST NEVER be written to daemon disk!")
	}
	var env secretsDiskEnvelope
	if err := json.Unmarshal(rawDisk, &env); err != nil {
		t.Fatal(err)
	}
	if env.Version != 3 || env.RecoveryKeyID != keyID1 || env.RecoveryWrapNonce == "" || env.RecoveryWrapCT == "" {
		t.Fatalf("missing v3 Slot 2 metadata in secrets.json: %+v", env)
	}

	// 2. Save secrets, lock vault, verify recoveryAvailable persists across Lock() and fresh restart!
	resp, cur = sealAndSend("rec-set", ex1, key1, map[string]any{
		"op": "set_secrets",
		"secrets": []map[string]any{
			{"name": "API_KEY", "value": secVal1, "ask": false},
			{"name": "DB_URL", "value": secVal2, "ask": true},
		},
	}, cur)
	if resp["count"] != float64(2) || resp["recoveryAvailable"] != true {
		t.Fatalf("set_secrets should preserve recoveryAvailable=true: %+v", resp)
	}

	resp, cur = sealAndSend("rec-lock", ex1, key1, map[string]any{"op": "secrets_lock"}, cur)
	if resp["locked"] != true || resp["recoveryAvailable"] != true {
		t.Fatalf("locked vault must still report recoveryAvailable=true: %+v", resp)
	}
	// Fresh restart store also sees recoveryAvailable=true while locked!
	reloaded := newSecretsStore(h.dir)
	if !reloaded.IsLocked() || !reloaded.RecoveryAvailable() {
		t.Fatalf("reloaded locked vault must detect recoveryAvailable=true (locked=%v rec=%v)", reloaded.IsLocked(), reloaded.RecoveryAvailable())
	}

	// Register a synthetic mid-turn unlock waiter to prove secrets_recover wakes paused tools!
	waitReqID, waitCh, waitCleanup := h.server.secretsStore().RegisterUnlockWaiter("sess_rec_wait", "bash", []string{"API_KEY"})
	defer waitCleanup()
	if waitReqID == "" {
		t.Fatal("expected unlock waiter registered while locked")
	}

	// 3. Sealed recovery error paths: wrong recovery key + short password.
	ex2, key2, cur := doExchange("rec-ex2", cur)
	wsRecStart := cur
	badKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32))
	resp, cur = sealAndSend("rec-badkey", ex2, key2, map[string]any{
		"op":          "secrets_recover",
		"recoveryKey": badKey,
		"newPassword": pass2,
	}, cur)
	if resp["error"] != "Invalid or expired recovery key" || resp["locked"] != true {
		t.Fatalf("expected Invalid or expired recovery key, got %+v", resp)
	}
	resp, cur = sealAndSend("rec-shortpw", ex2, key2, map[string]any{
		"op":          "secrets_recover",
		"recoveryKey": recKey1,
		"newPassword": "123",
	}, cur)
	if !strings.Contains(resp["error"].(string), "at least 6") || resp["locked"] != true {
		t.Fatalf("expected short password error, got %+v", resp)
	}

	// 4. Sealed recovery with valid recKey1 + pass2 -> unlocks vault, preserves ALL secrets, rotates recovery key!
	resp, cur = sealAndSend("rec-ok", ex2, key2, map[string]any{
		"op":          "secrets_recover",
		"recoveryKey": recKey1,
		"newPassword": pass2,
	}, cur)
	if resp["error"] != "" || resp["locked"] != false || resp["configured"] != true || resp["recoveryAvailable"] != true || resp["count"] != float64(2) {
		t.Fatalf("sealed secrets_recover failed: %+v", resp)
	}
	secs, _ := resp["secrets"].([]any)
	if len(secs) != 2 || secs[0].(map[string]any)["value"] != secVal1 || secs[1].(map[string]any)["value"] != secVal2 {
		t.Fatalf("recovered secrets mismatch: %+v", secs)
	}

	// Paused tool waiter must have woken with "unlocked" and emitted secrets_unlock_resolved!
	select {
	case outcome := <-waitCh:
		if outcome != "unlocked" {
			t.Fatalf("expected waiter outcome=unlocked, got %q", outcome)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for paused tool waiter to wake on secrets_recover")
	}
	_, cur = waitEventTimeout(t, h, wsRecStart, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "secrets_unlock_resolved" && m["requestId"] == waitReqID && m["outcome"] == "unlocked"
	})

	gwMu.Lock()
	recKey2 := storedRecKey
	keyID2 := storedKeyID
	p2 := putCount
	gwMu.Unlock()
	if recKey2 == "" || recKey2 == recKey1 || keyID2 == "" || keyID2 == keyID1 || p2 != 2 {
		t.Fatalf("expected recovery key rotation on recover: keyID1=%q keyID2=%q putCount=%d", keyID1, keyID2, p2)
	}

	// ZERO plaintext recoveryKey1, recoveryKey2, pass2, or secrets on the raw WS wire!
	h.mu.Lock()
	for i := wsRecStart; i < len(h.sent); i++ {
		raw, _ := json.Marshal(h.sent[i])
		frame := string(raw)
		for _, forbidden := range []string{recKey1, recKey2, pass2, secVal1, secVal2} {
			if strings.Contains(frame, forbidden) {
				h.mu.Unlock()
				t.Fatalf("WS frame %d leaked plaintext %q during sealed recovery!", i, forbidden)
			}
		}
	}
	h.mu.Unlock()

	// 5. Verify old password rejected, old recoveryKey1 rejected, new password pass2 works!
	h.server.secretsStore().Lock()
	if _, err := h.server.secretsStore().Unlock(pass1); err == nil {
		t.Fatal("old forgotten password MUST fail after recovery")
	}
	if _, err := h.server.secretsStore().Recover(recKey1, "another-pass-99"); err == nil {
		t.Fatal("old rotated recoveryKey1 MUST fail after recovery")
	}
	gotEntries, err := h.server.secretsStore().Unlock(pass2)
	if err != nil || len(gotEntries) != 2 || gotEntries[0].Value != secVal1 || gotEntries[1].Value != secVal2 {
		t.Fatalf("unlock with new password failed: err=%v entries=%+v", err, gotEntries)
	}

	// 6. ChangePassword keeps Slot 2 intact -> recKey2 STILL recovers after ChangePassword!
	if _, err := h.server.secretsStore().ChangePassword(pass2, pass3); err != nil {
		t.Fatalf("ChangePassword failed: %v", err)
	}
	h.server.secretsStore().Lock()
	// Also test direct WS RPC secrets_recover fallback when gateway push fails during rotation (keeps Slot 2 intact!).
	gwMu.Lock()
	failPuts = true
	gwMu.Unlock()
	h.send(map[string]any{
		"type":        "secrets_recover",
		"requestId":   "rec-direct",
		"recoveryKey": recKey2,
		"newPassword": pass4,
	})
	evDirect, _ := waitEventTimeout(t, h, cur, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "secrets_data" && m["requestId"] == "rec-direct"
	})
	if evDirect["error"] != "" || evDirect["locked"] != false || evDirect["recoveryAvailable"] != true || evDirect["count"] != 2 {
		t.Fatalf("direct secrets_recover fallback failed: %+v", evDirect)
	}
	// Since gateway PUT failed during rotation, recKey2 was preserved intact so recovery isn't lost!
	h.server.secretsStore().Lock()
	if _, err := h.server.secretsStore().Unlock(pass4); err != nil {
		t.Fatalf("unlock with pass4 failed: %v", err)
	}

	// 7. Reset sends DELETE /api/indirect-code/daemon/vault-recovery and clears recoveryAvailable.
	if err := h.server.secretsStore().Reset(); err != nil {
		t.Fatalf("Reset failed: %v", err)
	}
	gwMu.Lock()
	dc := deleteCount
	gwMu.Unlock()
	if dc != 1 {
		t.Fatalf("expected Reset to call DELETE /api/indirect-code/daemon/vault-recovery once, got %d", dc)
	}
	if h.server.secretsStore().RecoveryAvailable() {
		t.Fatal("expected recoveryAvailable=false after Reset")
	}

	// 8. Offline/failing gateway during Setup still succeeds gracefully with recoveryAvailable=false.
	if _, err := h.server.secretsStore().Setup("offline-pass-1"); err != nil {
		t.Fatalf("Setup should succeed gracefully when gateway returns 503: %v", err)
	}
	if h.server.secretsStore().RecoveryAvailable() {
		t.Fatal("expected recoveryAvailable=false when gateway PUT failed during Setup")
	}

	// 9. Backwards-compatible legacy v2 envelope: Unlock, UnlockWithKey, SetSecrets, and ChangePassword upgrade to v3!
	v2Dir := t.TempDir()
	v2Salt := make([]byte, secretsSaltBytes)
	_, _ = rand.Read(v2Salt)
	v2Key, err := pbkdf2.Key(sha256.New, "legacy-v2-pass", v2Salt, 2000, secretsKeyBytes)
	if err != nil {
		t.Fatal(err)
	}
	v2Raw, err := marshalV2Envelope(v2Key, v2Salt, 2000, []SecretEntry{{Name: "LEGACY_KEY", Value: "v2-secret-val", Ask: false}})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeSecretsFileAtomic(filepath.Join(v2Dir, secretsFileName), v2Raw); err != nil {
		t.Fatal(err)
	}
	v2Store := newSecretsStore(v2Dir)
	if !v2Store.IsLocked() || v2Store.RecoveryAvailable() {
		t.Fatalf("v2 store should boot locked with recoveryAvailable=false")
	}
	if err := v2Store.UnlockWithKey(v2Key); err != nil {
		t.Fatalf("v2 UnlockWithKey failed: %v", err)
	}
	v2Store.Lock()
	v2Entries, err := v2Store.Unlock("legacy-v2-pass")
	if err != nil || len(v2Entries) != 1 || v2Entries[0].Value != "v2-secret-val" {
		t.Fatalf("v2 Unlock failed: err=%v entries=%+v", err, v2Entries)
	}
	if _, err := v2Store.SetSecrets([]SecretEntry{{Name: "LEGACY_KEY", Value: "v2-updated-val"}}); err != nil {
		t.Fatalf("v2 SetSecrets failed: %v", err)
	}
	// ChangePassword upgrades v2 -> v3 transparently!
	gwMu.Lock()
	failPuts = false
	gwMu.Unlock()
	v2Store.SetRecoveryClient(newGatewayRecoveryClient(h.cfg))
	if _, err := v2Store.ChangePassword("legacy-v2-pass", "upgraded-v3-pass"); err != nil {
		t.Fatalf("v2->v3 ChangePassword upgrade failed: %v", err)
	}
	if !v2Store.RecoveryAvailable() {
		t.Fatal("expected v2->v3 upgrade to provision recoveryAvailable=true")
	}
	var upgradedEnv secretsDiskEnvelope
	upgradedRaw, _ := os.ReadFile(filepath.Join(v2Dir, secretsFileName))
	_ = json.Unmarshal(upgradedRaw, &upgradedEnv)
	if upgradedEnv.Version != 3 {
		t.Fatalf("expected upgraded envelope version 3, got %d", upgradedEnv.Version)
	}
}

func TestSecretsDiffReviewRegressions(t *testing.T) {
	withFastSecretsKDF(t)

	// 1. Go/TS NormalizeSecretName parity for digit followed by uppercase letter.
	for _, tc := range [][2]string{
		{"oauth2Token", "OAUTH2_TOKEN"},
		{"s3BucketName", "S3_BUCKET_NAME"},
		{"v2ApiKey", "V2_API_KEY"},
	} {
		got, err := NormalizeSecretName(tc[0])
		if err != nil || got != tc[1] {
			t.Fatalf("NormalizeSecretName(%q) = %q, %v; want %q", tc[0], got, err, tc[1])
		}
	}

	// 2. Pinned secrets survive mid-tool vault Lock(), value edit, and Reset(),
	//    and monotonic Revision() increments even when count stays identical.
	const rawSecret = "sk_pinned_inflight_9988776655"
	store := newSecretsStore(t.TempDir())
	if _, err := store.Setup("vault-pass-123"); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if _, err := store.SetSecrets([]SecretEntry{{Name: "API_TOKEN", Value: rawSecret, Ask: false}}); err != nil {
		t.Fatalf("SetSecrets: %v", err)
	}
	rev1 := store.Revision()
	if _, err := store.SetSecrets([]SecretEntry{{Name: "API_TOKEN", Value: rawSecret, Ask: true}}); err != nil {
		t.Fatalf("SetSecrets (edit ask): %v", err)
	}
	rev2 := store.Revision()
	if rev2 <= rev1 {
		t.Fatalf("expected Revision() to advance on ask-only edit: rev1=%d rev2=%d", rev1, rev2)
	}

	w := &turnBridge{env: workerEnv{secrets: store}}
	w.pinSubstitutedSecrets([]SecretEntry{{Name: "API_TOKEN", Value: rawSecret}})

	// Lock vault while tool is in flight: pinned redaction must STILL scrub rawSecret!
	store.Lock()
	if got := w.redactSecretString("output=" + rawSecret); strings.Contains(got, rawSecret) || !strings.Contains(got, "$[SECRET:API_TOKEN]$") {
		t.Fatalf("mid-tool Lock leaked pinned secret: %q", got)
	}
	tr := w.redactToolResult(core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: "token=" + rawSecret}},
	})
	if tb := tr.Content[0].(provider.TextBlock).Text; strings.Contains(tb, rawSecret) || !strings.Contains(tb, "$[SECRET:API_TOKEN]$") {
		t.Fatalf("mid-tool Lock leaked pinned secret in ToolResult: %q", tb)
	}
	// Reset vault while tool is in flight: pinned redaction still scrubs!
	if err := store.Reset(); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if got := w.redactSecretString("post-reset=" + rawSecret); strings.Contains(got, rawSecret) {
		t.Fatalf("mid-tool Reset leaked pinned secret: %q", got)
	}
	w.clearPinnedSecrets()
	if w.hasPinnedSecrets() {
		t.Fatal("clearPinnedSecrets did not clear pinned entries")
	}

	// 3. Goal Judge redacts secret values read from brain/ runner logs AND verdict fields.
	if _, err := store.Setup("vault-pass-456"); err != nil {
		t.Fatalf("Setup #2: %v", err)
	}
	if _, err := store.SetSecrets([]SecretEntry{{Name: "RUNNER_SECRET", Value: rawSecret}}); err != nil {
		t.Fatalf("SetSecrets #2: %v", err)
	}
	workDir := t.TempDir()
	brainDir := t.TempDir()
	logPath := filepath.Join(brainDir, "job1.log")
	if err := os.WriteFile(logPath, []byte("runner output: "+rawSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var seenByJudgeLLM string
	client := &scriptedProvider{
		steps: []func(req provider.Request) ([]provider.Event, error){
			func(req provider.Request) ([]provider.Event, error) {
				return goalToolCallEvents("j1", "read", map[string]any{"path": logPath}), nil
			},
			func(req provider.Request) ([]provider.Event, error) {
				b, _ := json.Marshal(req.Messages)
				seenByJudgeLLM = string(b)
				return goalToolCallEvents("j2", submitGoalVerdictToolName, map[string]any{
					"verdict":       "continue",
					"reason":        "saw " + rawSecret,
					"feedback":      "check " + rawSecret,
					"missing_items": []string{"fix " + rawSecret},
				}), nil
			},
		},
	}
	verdict, err := runGoalJudge(context.Background(), client, provider.Model{ID: "test-m", ContextWindow: 100000, MaxOutput: 4096}, "test-m", "sess_judge_sec", goalJudgeInput{
		Goal:             &core.GoalState{ID: "g1", Phase: core.GoalPhaseActive, Objective: "Ship safely", CompletionCriteria: []string{"No leaks"}},
		AgentSummary:     "summary with " + rawSecret,
		CWD:              workDir,
		BrainDir:         brainDir,
		AccessMode:       "auto",
		Now:              time.Now(),
		RedactText:       store.RedactText,
		RedactToolResult: store.RedactToolResult,
	})
	if err != nil {
		t.Fatalf("runGoalJudge: %v", err)
	}
	if strings.Contains(seenByJudgeLLM, rawSecret) {
		t.Fatalf("Goal Judge sent raw secret from brain log to LLM provider: %s", seenByJudgeLLM)
	}
	if !strings.Contains(seenByJudgeLLM, "$[SECRET:RUNNER_SECRET]$") {
		t.Fatalf("Goal Judge did not receive redacted placeholder for brain log: %s", seenByJudgeLLM)
	}
	for label, val := range map[string]string{
		"AgentSummary": verdict.AgentSummary,
		"Reason":       verdict.Reason,
		"Feedback":     verdict.Feedback,
		"MissingItems": strings.Join(verdict.MissingItems, ","),
	} {
		if strings.Contains(val, rawSecret) {
			t.Fatalf("Goal Judge verdict.%s leaked raw secret: %q", label, val)
		}
	}

	// 4. get_session_file redacts secrets from brain/ runner logs over the relay.
	h := newWSHarness(t)
	h.server.secrets = store
	sid := "sess_brain_redact"
	bDir := newDiskStore(h.dir).brainDir(sid)
	if err := os.MkdirAll(bDir, 0o755); err != nil {
		t.Fatal(err)
	}
	brainLog := filepath.Join(bDir, "cmd.log")
	if err := os.WriteFile(brainLog, []byte("secret_line="+rawSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := &SessionRecord{
		ID:          sid,
		CWD:         workDir,
		Title:       "Brain Redact",
		Status:      "idle",
		Model:       "m",
		Options:     SessionOptions{Mode: "agentic", Access: "auto"},
		SessionKind: SessionKindMain,
	}
	if err := newDiskStore(h.dir).saveSessionSync(rec); err != nil {
		t.Fatal(err)
	}
	h.send(map[string]any{
		"type":      "get_session_file",
		"requestId": "req-brain-log",
		"sessionId": sid,
		"path":      brainLog,
	})
	ev, _ := waitEventTimeout(t, h, 0, 5*time.Second, func(m map[string]any) bool {
		return m["type"] == "session_file_data" && m["requestId"] == "req-brain-log"
	})
	txt, _ := ev["text"].(string)
	if strings.Contains(txt, rawSecret) || !strings.Contains(txt, "$[SECRET:RUNNER_SECRET]$") {
		t.Fatalf("get_session_file brain log leaked raw secret: %+v", ev)
	}
}
