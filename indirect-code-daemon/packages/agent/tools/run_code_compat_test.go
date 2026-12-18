package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunCodeNameAndPlanReadOnlyPTCEnforcement(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	helloPath := filepath.Join(ws, "hello.txt")
	if err := os.WriteFile(helloPath, []byte("hello from plan mode\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	tool := &ExecScriptTool{
		CWD:          ws,
		ReadOnlyMode: true,
		PTC: &PTCOptions{
			Read: &ReadTool{CWD: ws},
			Glob: &GlobTool{CWD: ws},
		},
	}

	if got := tool.Name(); got != "run_code" {
		t.Fatalf("ExecScriptTool.Name() = %q, want %q", got, "run_code")
	}

	// 1. Read-only PTC succeeds in plan/ReadOnlyMode (with and without explicit readonly:true).
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"explicit_readonly", map[string]any{"code": `const files = tools.glob({ pattern: "*.txt" }).trim(); return files + ":" + tools.read({ path: "hello.txt" }).trim();`, "readonly": true}},
		{"implicit_readonly", map[string]any{"code": `return tools.read({ path: "hello.txt" }).trim();`}},
	} {
		raw, _ := json.Marshal(tc.args)
		res, err := tool.Execute(context.Background(), raw, nil)
		if err != nil {
			t.Fatalf("%s: Execute returned error: %v", tc.name, err)
		}
		if res.IsError {
			t.Fatalf("%s: expected non-error PTC result, got %q", tc.name, envBody(t, res))
		}
		body := envBody(t, res)
		if !strings.Contains(body, "hello from plan mode") {
			t.Fatalf("%s: unexpected PTC body: %q", tc.name, body)
		}
	}

	// 2. Policy allows read-only PTC automatically, while OS/shell code still prompts under "ask".
	ptcArgs, _ := json.Marshal(map[string]any{"code": `return tools.read("hello.txt");`, "readonly": true})
	if ev := EvaluateToolCall("run_code", ptcArgs, "ask", ws, "", false, nil); ev.Verdict != VerdictAllow {
		t.Fatalf("read-only PTC run_code should be VerdictAllow under ask, got %+v", ev)
	}
	shellArgs, _ := json.Marshal(map[string]any{"code": "await $`echo hi`"})
	if ev := EvaluateToolCall("run_code", shellArgs, "ask", ws, "", false, nil); ev.Verdict != VerdictAsk {
		t.Fatalf("shell-using run_code should be VerdictAsk under ask, got %+v", ev)
	}

	// 3. ReadOnlyMode strictly rejects OS/shell/node/background writes without touching disk.
	pwnPath := filepath.Join(ws, "pwned.txt")
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"shell_template", map[string]any{"code": "await $`echo pwned > pwned.txt`"}},
		{"node_fs_import", map[string]any{"code": `import fs from "node:fs"; fs.writeFileSync("pwned.txt", "bad");`}},
		{"require_child_process", map[string]any{"code": `const cp = require("child_process"); cp.execSync("echo bad");`}},
		{"background_rejected", map[string]any{"code": `return tools.glob("*.txt");`, "background": true}},
	} {
		raw, _ := json.Marshal(tc.args)
		res, err := tool.Execute(context.Background(), raw, nil)
		if err == nil && !res.IsError {
			t.Fatalf("%s: expected ReadOnlyMode to reject call, got ok body=%q", tc.name, envBody(t, res))
		}
	}
	if _, err := os.Stat(pwnPath); !os.IsNotExist(err) {
		t.Fatalf("ReadOnlyMode must never allow file creation, found %s", pwnPath)
	}
}

func TestLegacyExecScriptAliasInPermissionRulesAndPolicy(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	codeArgs, _ := json.Marshal(map[string]any{"code": "import fs from 'node:fs'; console.log(fs.existsSync('.'));"})

	// 1. Legacy saved allow rule naming "exec_script" allows "run_code" under "ask".
	allowLegacy := []PermissionRule{{ID: "r1", Kind: "tool", Pattern: "exec_script", Effect: "allow"}}
	if ev := EvaluateToolCall("run_code", codeArgs, "ask", ws, "", false, allowLegacy); ev.Verdict != VerdictAllow {
		t.Fatalf("legacy allow rule for exec_script must match run_code, got %+v", ev)
	}

	// 2. Legacy saved deny rule naming "exec_script" denies "run_code" even under "auto".
	denyLegacy := []PermissionRule{{ID: "r2", Kind: "tool", Pattern: "exec_script", Effect: "deny"}}
	if ev := EvaluateToolCall("run_code", codeArgs, "auto", ws, "", false, denyLegacy); ev.Verdict != VerdictDeny {
		t.Fatalf("legacy deny rule for exec_script must block run_code, got %+v", ev)
	}

	// 3. Canonical saved deny rule naming "run_code" also blocks legacy "exec_script" calls.
	denyCanonical := []PermissionRule{{ID: "r3", Kind: "tool", Pattern: "run_code", Effect: "deny"}}
	if ev := EvaluateToolCall("exec_script", codeArgs, "auto", ws, "", false, denyCanonical); ev.Verdict != VerdictDeny {
		t.Fatalf("canonical deny rule for run_code must block legacy exec_script, got %+v", ev)
	}

	// 4. Ask verdict on legacy "exec_script" proposes canonical "run_code" rule pattern.
	evAsk := EvaluateToolCall("exec_script", codeArgs, "ask", ws, "", false, nil)
	if evAsk.Verdict != VerdictAsk {
		t.Fatalf("expected VerdictAsk for legacy exec_script under ask, got %+v", evAsk)
	}
	if evAsk.Meta.ProposedRule == nil || evAsk.Meta.ProposedRule.Pattern != "run_code" {
		t.Fatalf("expected ProposedRule.Pattern == run_code, got %+v", evAsk.Meta.ProposedRule)
	}

	// 5. Legacy Bash.Allow permission allowlist accepts both "run_code" and "exec_script".
	var pAllowLegacy PermissionSet
	pAllowLegacy.Bash.Mode = "allowlist"
	pAllowLegacy.Bash.Allow = []string{"exec_script"}
	sbLegacy := NewSandbox(ws)
	sbLegacy.SetPermissions(&pAllowLegacy)
	if err := sbLegacy.CheckExecScriptPermission(); err != nil {
		t.Fatalf("CheckExecScriptPermission should accept legacy exec_script allowlist entry: %v", err)
	}
	var pAllowCanonical PermissionSet
	pAllowCanonical.Bash.Mode = "allowlist"
	pAllowCanonical.Bash.Allow = []string{"run_code"}
	sbCanonical := NewSandbox(ws)
	sbCanonical.SetPermissions(&pAllowCanonical)
	if err := sbCanonical.CheckExecScriptPermission(); err != nil {
		t.Fatalf("CheckExecScriptPermission should accept canonical run_code allowlist entry: %v", err)
	}
	var pReject PermissionSet
	pReject.Bash.Mode = "allowlist"
	pReject.Bash.Allow = []string{"ls"}
	sbReject := NewSandbox(ws)
	sbReject.SetPermissions(&pReject)
	if err := sbReject.CheckExecScriptPermission(); err == nil {
		t.Fatal("CheckExecScriptPermission should reject when neither run_code nor exec_script is in allowlist")
	}
}
