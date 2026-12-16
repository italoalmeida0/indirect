package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/italoalmeida0/unish/pkg/unish"
	"indirect/indirect-code-daemon/packages/core"
)

type spyChangeTracker struct {
	reads []string
}

func (s *spyChangeTracker) NoteRead(absPath, content string)                 { s.reads = append(s.reads, absPath) }
func (s *spyChangeTracker) NoteWrite(absPath string, existed bool, o string) {}
func (s *spyChangeTracker) NoteEditBefore(absPath, beforeContent string)     {}
func (s *spyChangeTracker) NoteBinaryNew(absPath string)                     {}
func (s *spyChangeTracker) NoteBinaryEdit(absPath string, tooLarge bool)     {}

func TestAllowReadOnlyExtraAcrossSandboxPolicyJailAndReadTool(t *testing.T) {
	ws := t.TempDir()
	mcpDir := t.TempDir()

	wsFile := filepath.Join(ws, "hello.txt")
	if err := os.WriteFile(wsFile, []byte("workspace hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	schemaFile := filepath.Join(mcpDir, "github", "list_issues.json")
	if err := os.MkdirAll(filepath.Dir(schemaFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(schemaFile, []byte(`{"name":"list_issues"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Sandbox CheckReadPath / CheckWritePath across modes
	for _, mode := range []string{"ask", "auto", "full"} {
		sb := NewSandbox(ws)
		sb.AllowReadOnlyExtra(mcpDir)
		sb.SetInteractivePolicy(mode, []PermissionRule{
			// Even an explicit fs_write allow rule MUST NOT unlock extraReadOnlyRoots!
			{Effect: "allow", Kind: "fs_write", Pattern: filepath.ToSlash(mcpDir) + "/**"},
		})

		if err := sb.CheckReadPath(schemaFile); err != nil {
			t.Fatalf("mode=%s CheckReadPath(schemaFile) unexpected error: %v", mode, err)
		}
		if err := sb.CheckWritePath(schemaFile); err == nil {
			t.Fatalf("mode=%s CheckWritePath(schemaFile) MUST hard-deny writes under extraReadOnlyRoots", mode)
		}

		// Explicit fs_read deny still blocks reads inside extraReadOnlyRoots
		sb.UpdateRules([]PermissionRule{
			{Effect: "deny", Kind: "fs_read", Pattern: filepath.ToSlash(mcpDir) + "/**"},
		})
		if err := sb.CheckReadPath(schemaFile); err == nil {
			t.Fatalf("mode=%s CheckReadPath should respect explicit fs_read deny rule", mode)
		}
	}

	// 2. EvaluateToolCallWithExtraRO / EvaluateFSCheckWithReadOnly
	for _, mode := range []string{"ask", "auto", "full"} {
		allowWrite := []PermissionRule{{Effect: "allow", Kind: "fs_write", Pattern: filepath.ToSlash(mcpDir) + "/**"}}
		evRead := EvaluateToolCallWithExtraRO("read", json.RawMessage(`{"path":`+jsonQuote(schemaFile)+`}`), mode, ws, "", false, nil, []string{mcpDir})
		if evRead.Verdict != VerdictAllow {
			t.Fatalf("mode=%s read in extraReadOnlyRoots = %v, want VerdictAllow", mode, evRead.Verdict)
		}
		evWrite := EvaluateToolCallWithExtraRO("write", json.RawMessage(`{"path":`+jsonQuote(schemaFile)+`,"content":"pwn"}`), mode, ws, "", false, allowWrite, []string{mcpDir})
		if evWrite.Verdict != VerdictDeny {
			t.Fatalf("mode=%s write in extraReadOnlyRoots = %v, want VerdictDeny", mode, evWrite.Verdict)
		}
		// Explicit fs_read deny overrides read-only extra root
		denyRead := []PermissionRule{{Effect: "deny", Kind: "fs_read", Pattern: filepath.ToSlash(mcpDir) + "/**"}}
		evReadDeny := EvaluateToolCallWithExtraRO("read", json.RawMessage(`{"path":`+jsonQuote(schemaFile)+`}`), mode, ws, "", false, denyRead, []string{mcpDir})
		if evReadDeny.Verdict != VerdictDeny {
			t.Fatalf("mode=%s explicit fs_read deny in extraReadOnlyRoots = %v, want VerdictDeny", mode, evReadDeny.Verdict)
		}
	}

	// 3. PolicyRuntime (unish_jail.go) enforces ExtraReadOnlyRoots in ALL modes
	for _, mode := range []string{"ask", "auto", "full"} {
		sb := NewSandbox(ws)
		sb.AllowReadOnlyExtra(mcpDir)
		sb.SetInteractivePolicy(mode, []PermissionRule{
			{Effect: "allow", Kind: "fs_write", Pattern: filepath.ToSlash(mcpDir) + "/**"},
		})
		spec := sb.BuildRuntimeJail("")
		if spec == nil || len(spec.ExtraReadOnlyRoots) != 1 {
			t.Fatalf("mode=%s BuildRuntimeJail missing ExtraReadOnlyRoots: %+v", mode, spec)
		}
		// Even with an approver that approves everything, writes MUST hard-deny.
		approveAll := func(ctx context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
			return MidExecApprovalResp{Decision: "once"}, nil
		}
		rt, err := NewPolicyRuntime(*spec, nil, approveAll)
		if err != nil {
			t.Fatalf("mode=%s NewPolicyRuntime: %v", mode, err)
		}
		if err := rt.Hook().CheckAccess(context.Background(), unish.AccessRequest{
			Op:      unish.OpRead,
			Path:    schemaFile,
			RawPath: schemaFile,
		}); err != nil {
			t.Fatalf("mode=%s PolicyRuntime OpRead on extraReadOnlyRoot failed: %v", mode, err)
		}
		for _, op := range []unish.AccessOp{unish.OpWrite, unish.OpDelete, unish.OpLink} {
			if err := rt.Hook().CheckAccess(context.Background(), unish.AccessRequest{
				Op:      op,
				Path:    schemaFile,
				RawPath: schemaFile,
			}); err == nil {
				t.Fatalf("mode=%s PolicyRuntime op=%v on extraReadOnlyRoot MUST deny", mode, op)
			}
		}
	}

	// 4. ReadTool skips Changes.NoteRead for extraReadOnlyRoots, keeps NoteRead for workspace
	sb := NewSandbox(ws)
	sb.AllowReadOnlyExtra(mcpDir)
	sb.SetInteractivePolicy("auto", nil)
	spy := &spyChangeTracker{}
	readTool := &ReadTool{
		CWD:     ws,
		Sandbox: sb,
		Changes: spy,
	}
	if _, err := readTool.Execute(context.Background(), json.RawMessage(`{"path":`+jsonQuote(schemaFile)+`}`), nil); err != nil {
		t.Fatalf("ReadTool on extraReadOnlyRoots failed: %v", err)
	}
	if len(spy.reads) != 0 {
		t.Fatalf("ReadTool MUST skip NoteRead under extraReadOnlyRoots, got %+v", spy.reads)
	}
	if _, err := readTool.Execute(context.Background(), json.RawMessage(`{"path":`+jsonQuote(wsFile)+`}`), nil); err != nil {
		t.Fatalf("ReadTool on workspace file failed: %v", err)
	}
	if len(spy.reads) != 1 {
		t.Fatalf("ReadTool should still record NoteRead for normal workspace file, got %+v", spy.reads)
	}
}

func TestAllowReadOnlyExtraRejectsEscapingSymlink(t *testing.T) {
	ws := t.TempDir()
	mcpDir := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(mcpDir, "escape.json")
	if err := os.Symlink(secret, escapeLink); err != nil {
		t.Skipf("symlinks unavailable in this environment: %v", err)
	}

	sb := NewSandbox(ws)
	sb.AllowReadOnlyExtra(mcpDir)
	sb.SetInteractivePolicy("auto", nil)
	if err := sb.CheckReadPath(escapeLink); err == nil {
		t.Fatal("CheckReadPath MUST reject symlink escaping extraReadOnlyRoots")
	}
	ev := EvaluateToolCallWithExtraRO("read", json.RawMessage(`{"path":`+jsonQuote(escapeLink)+`}`), "auto", ws, "", false, nil, []string{mcpDir})
	if ev.Verdict != VerdictDeny {
		t.Fatalf("EvaluateToolCallWithExtraRO escaping symlink = %v, want VerdictDeny", ev.Verdict)
	}
	for _, mode := range []string{"auto", "full"} {
		evBash := EvaluateToolCallWithExtraRO("bash", json.RawMessage(`{"command":`+jsonQuote("cat "+filepath.ToSlash(escapeLink))+`}`), mode, ws, "", false, nil, []string{mcpDir})
		if evBash.Verdict != VerdictDeny {
			t.Fatalf("mode=%s bash cat escaping symlink = %v, want VerdictDeny", mode, evBash.Verdict)
		}
	}
}

func TestBashEvaluateToolCallWithExtraReadOnlyRoots(t *testing.T) {
	ws := t.TempDir()
	mcpDir := t.TempDir()
	schemaFile := filepath.Join(mcpDir, "github", "list_issues.json")
	if err := os.MkdirAll(filepath.Dir(schemaFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(schemaFile, []byte(`{"name":"list_issues"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	schemaSlash := filepath.ToSlash(schemaFile)

	// 1. In auto mode, reading a file inside extraReadOnlyRoots via bash returns VerdictAllow (not VerdictAsk).
	evReadAuto := EvaluateToolCallWithExtraRO(
		"bash",
		json.RawMessage(`{"command":`+jsonQuote("cat "+schemaSlash)+`}`),
		"auto", ws, "", false, nil, []string{mcpDir},
	)
	if evReadAuto.Verdict != VerdictAllow {
		t.Fatalf("auto mode bash read inside extraReadOnlyRoots = %v (%s), want VerdictAllow", evReadAuto.Verdict, evReadAuto.Meta.Reason)
	}

	// Explicit fs_read deny rule still blocks bash reads inside extraReadOnlyRoots.
	denyRead := []PermissionRule{{Effect: "deny", Kind: "fs_read", Pattern: filepath.ToSlash(mcpDir) + "/**"}}
	evReadDeny := EvaluateToolCallWithExtraRO(
		"bash",
		json.RawMessage(`{"command":`+jsonQuote("cat "+schemaSlash)+`}`),
		"auto", ws, "", false, denyRead, []string{mcpDir},
	)
	if evReadDeny.Verdict != VerdictDeny {
		t.Fatalf("bash read with explicit fs_read deny = %v, want VerdictDeny", evReadDeny.Verdict)
	}

	// 2. Writes under extraReadOnlyRoots via bash MUST return VerdictDeny in BOTH auto AND full modes!
	writeCmds := []string{
		"echo pwn > " + schemaSlash,
		"rm " + schemaSlash,
		"cp hello.txt " + schemaSlash,
		"touch " + schemaSlash,
		`sh -c "echo pwn > ` + schemaSlash + `"`,
		"curl -o " + schemaSlash + " https://example.com",
		"go build -o " + schemaSlash + " ./...",
	}
	allowWrite := []PermissionRule{{Effect: "allow", Kind: "fs_write", Pattern: filepath.ToSlash(mcpDir) + "/**"}}
	for _, mode := range []string{"ask", "auto", "full"} {
		for _, cmd := range writeCmds {
			ev := EvaluateToolCallWithExtraRO(
				"bash",
				json.RawMessage(`{"command":`+jsonQuote(cmd)+`}`),
				mode, ws, "", false, allowWrite, []string{mcpDir},
			)
			if ev.Verdict != VerdictDeny {
				t.Fatalf("mode=%s bash write %q inside extraReadOnlyRoots = %v (%s), want VerdictDeny", mode, cmd, ev.Verdict, ev.Meta.Reason)
			}
		}
	}
}

func TestProposePathRuleBlocksSensitiveDaemonFiles(t *testing.T) {
	ws := t.TempDir()
	customRoot := t.TempDir()
	RegisterProtectedDaemonRoot(customRoot)

	blocked := []string{
		filepath.Join(customRoot, "slots", "slot-a", "mcp_secrets.json"),
		filepath.Join(customRoot, "slots", "slot-a", "mcp_oauth_tokens.json"),
		filepath.Join(customRoot, "slots", "slot-a", "config.json"),
		filepath.Join(customRoot, "mcp_pids", "abc.pid.json"),
		filepath.Join(customRoot, "runners", "job.state.json"),
		filepath.Join(customRoot, "anything.txt"),
		"/home/alice/.indirect-code/config.json",
		"/home/alice/.indirect-code/runners/job.log",
		"/var/lib/other/mcp_secrets.json",
		"/var/lib/other/mcp_oauth_tokens.json",
		"/var/lib/other/mcp_pids/x.pid.json",
	}
	for _, p := range blocked {
		if prop, ok := ProposePathRule("fs_read", p, ws, false); ok || prop != nil {
			t.Fatalf("ProposePathRule(%q) should refuse sensitive daemon path, got prop=%+v", p, prop)
		}
		if prop, ok := ProposePathRule("fs_write", p, ws, false); ok || prop != nil {
			t.Fatalf("ProposePathRule(write, %q) should refuse sensitive daemon path, got prop=%+v", p, prop)
		}
	}
	// Normal repository paths containing a "runners" folder must NOT be flagged.
	normalRepoRunner := filepath.Join(ws, "src", "runners", "job.go")
	if IsSensitiveDaemonPath(normalRepoRunner) {
		t.Fatalf("IsSensitiveDaemonPath(%q) falsely flagged normal repository path", normalRepoRunner)
	}
}

func TestMCPPermissionRulesPrecedenceAndEvaluation(t *testing.T) {
	// Pattern normalization
	normCases := map[string]string{
		"mcp(github/create_issue)":    "github/create_issue",
		"MCP(github/*)":               "github/*",
		"mcp(*)":                      "*",
		"github/$list_resources":      "github/$list_resources",
		"mcp(github/$read_resource)":  "github/$read_resource",
		"*/*":                         "*",
	}
	for in, want := range normCases {
		got, err := NormalizeMCPPattern(in)
		if err != nil || got != want {
			t.Fatalf("NormalizeMCPPattern(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "mcp()", "github", "/tool", "github/", "has space/tool", "*/tool"} {
		if _, err := NormalizeMCPPattern(bad); err == nil {
			t.Fatalf("NormalizeMCPPattern(%q) should fail", bad)
		}
	}

	// ValidateAndNormalizeRule accepts allow | ask | deny and kind: mcp
	for _, eff := range []string{"allow", "ask", "deny"} {
		r, err := ValidateAndNormalizeRule(PermissionRule{
			Effect:  eff,
			Kind:    "mcp",
			Pattern: "mcp(github/create_issue)",
		})
		if err != nil || r.Pattern != "github/create_issue" || r.Effect != eff {
			t.Fatalf("ValidateAndNormalizeRule(%s): r=%+v err=%v", eff, r, err)
		}
	}

	// Strict Deny > Ask > Allow precedence
	rulesAllowAsk := []PermissionRule{
		{Effect: "allow", Kind: "mcp", Pattern: "github/create_issue"},
		{Effect: "ask", Kind: "mcp", Pattern: "github/*"},
	}
	if eff, _ := MatchRules(rulesAllowAsk, "mcp", "github/create_issue", ""); eff != "ask" {
		t.Fatalf("expected Ask > Allow, got %q", eff)
	}

	rulesAskDeny := []PermissionRule{
		{Effect: "allow", Kind: "mcp", Pattern: "github/create_issue"},
		{Effect: "ask", Kind: "mcp", Pattern: "github/create_issue"},
		{Effect: "deny", Kind: "mcp", Pattern: "*"},
	}
	if eff, _ := MatchRules(rulesAskDeny, "mcp", "github/create_issue", ""); eff != "deny" {
		t.Fatalf("expected Deny > Ask > Allow, got %q", eff)
	}

	// Baseline: Ask in "ask" AND "auto"; Allow in "full" unless explicit Deny/Ask
	for _, mode := range []string{"ask", "auto"} {
		ev := EvaluateMCPToolCall("github", "create_issue", mode, nil)
		if ev.Verdict != VerdictAsk {
			t.Fatalf("mode=%s default EvaluateMCPToolCall = %v, want VerdictAsk", mode, ev.Verdict)
		}
		if ev.Meta.ProposedRule == nil || ev.Meta.ProposedRule.Pattern != "github/create_issue" || ev.Meta.ProposedRule.Kind != "mcp" {
			t.Fatalf("unexpected ProposedRule: %+v", ev.Meta.ProposedRule)
		}
		if ev.Meta.AlternateRule == nil || ev.Meta.AlternateRule.Pattern != "github/*" || ev.Meta.AlternateRule.Kind != "mcp" {
			t.Fatalf("unexpected AlternateRule: %+v", ev.Meta.AlternateRule)
		}
	}

	if ev := EvaluateMCPToolCall("github", "create_issue", "full", nil); ev.Verdict != VerdictAllow {
		t.Fatalf("mode=full default EvaluateMCPToolCall = %v, want VerdictAllow", ev.Verdict)
	}
	if ev := EvaluateMCPToolCall("github", "create_issue", "full", rulesAllowAsk); ev.Verdict != VerdictAsk {
		t.Fatalf("mode=full with explicit Ask rule = %v, want VerdictAsk", ev.Verdict)
	}
	if ev := EvaluateMCPToolCall("github", "create_issue", "full", rulesAskDeny); ev.Verdict != VerdictDeny {
		t.Fatalf("mode=full with explicit Deny rule = %v, want VerdictDeny", ev.Verdict)
	}

	// Server wildcard allow permits tools + resource calls on that server in auto/ask
	srvAllow := []PermissionRule{{Effect: "allow", Kind: "mcp", Pattern: "mcp(github/*)"}}
	if ev := EvaluateMCPToolCall("github", "create_issue", "auto", srvAllow); ev.Verdict != VerdictAllow {
		t.Fatalf("server wildcard allow failed: %v", ev.Verdict)
	}
	if ev := EvaluateToolCall("list_resources", json.RawMessage(`{"server_name":"github"}`), "auto", "", "", false, srvAllow); ev.Verdict != VerdictAllow {
		t.Fatalf("list_resources with github/* allow = %v, want VerdictAllow", ev.Verdict)
	}
	if ev := EvaluateToolCall("read_resource", json.RawMessage(`{"server_name":"github","uri":"repo://x"}`), "auto", "", "", false, nil); ev.Verdict != VerdictAsk || ev.Meta.Target != "github/$read_resource" {
		t.Fatalf("read_resource default = %+v, want VerdictAsk on github/$read_resource", ev)
	}

	// CRITICAL: tool:"call_mcp_tool" allow rule MUST NEVER bypass Kind:"mcp"!
	toolAllowBypass := []PermissionRule{
		{Effect: "allow", Kind: "tool", Pattern: "call_mcp_tool"},
		{Effect: "allow", Kind: "tool", Pattern: "*"},
	}
	for _, mode := range []string{"ask", "auto"} {
		ev := EvaluateToolCall("call_mcp_tool", json.RawMessage(`{"server_name":"github","tool_name":"delete_repo"}`), mode, "", "", false, toolAllowBypass)
		if ev.Verdict != VerdictAsk {
			t.Fatalf("mode=%s tool:call_mcp_tool allow bypassed Kind:mcp! got %v", mode, ev.Verdict)
		}
		if ev.Meta.Capability != "mcp" || ev.Meta.Target != "github/delete_repo" {
			t.Fatalf("unexpected meta: %+v", ev.Meta)
		}
	}

	// Explicit tool:call_mcp_tool deny DOES still block
	toolDeny := []PermissionRule{{Effect: "deny", Kind: "tool", Pattern: "call_mcp_tool"}}
	evDeny := EvaluateToolCall("call_mcp_tool", json.RawMessage(`{"server_name":"github","tool_name":"list_issues"}`), "full", "", "", false, toolDeny)
	if evDeny.Verdict != VerdictDeny {
		t.Fatalf("tool:call_mcp_tool deny = %v, want VerdictDeny", evDeny.Verdict)
	}
}

func TestMaybeSpillOutputAtMCP10KiB(t *testing.T) {
	if MCPMaxOutputBytes != 10*1024 {
		t.Fatalf("MCPMaxOutputBytes = %d, want 10240", MCPMaxOutputBytes)
	}
	brainDir := t.TempDir()
	ctx := core.WithToolCallID(context.Background(), "call_mcp_42")

	// Exactly 10 KiB does NOT spill.
	exact := strings.Repeat("a", MCPMaxOutputBytes)
	if _, ok := MaybeSpillOutputAt(ctx, brainDir, exact, MCPMaxOutputBytes, "mcp-"); ok {
		t.Fatal("exact 10 KiB payload should not spill")
	}

	// 12 KiB spills at MCPMaxOutputBytes (10 KiB) with "mcp-" prefix,
	// while NOT spilling under default maybeSpillOutput (20 KiB).
	twelveK := strings.Repeat("line of mcp output data\n", 512) // 12288 bytes
	if _, ok := maybeSpillOutput(ctx, brainDir, twelveK); ok {
		t.Fatal("12 KiB should not spill under default 20 KiB threshold")
	}

	res, ok := MaybeSpillOutputAt(ctx, brainDir, twelveK, MCPMaxOutputBytes, "mcp-")
	if !ok {
		t.Fatal("expected 12 KiB to spill at 10 KiB MCP threshold")
	}
	if filepath.Base(res.Path) != "mcp-call_mcp_42.log" {
		t.Fatalf("spill filename = %q, want mcp-call_mcp_42.log", filepath.Base(res.Path))
	}
	diskBytes, err := os.ReadFile(res.Path)
	if err != nil || string(diskBytes) != twelveK {
		t.Fatalf("lossless spill file mismatch: err=%v len=%d", err, len(diskBytes))
	}

	attrs := ApplySpillAttrs([]core.Attr{{Key: "server", Value: "github"}}, res)
	attrMap := map[string]string{}
	for _, a := range attrs {
		attrMap[a.Key] = a.Value
	}
	if attrMap["spilled"] != "true" || attrMap["truncated"] != "true" || attrMap["spill_file"] != "mcp-call_mcp_42.log" || attrMap["server"] != "github" {
		t.Fatalf("unexpected ApplySpillAttrs output: %+v", attrs)
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
