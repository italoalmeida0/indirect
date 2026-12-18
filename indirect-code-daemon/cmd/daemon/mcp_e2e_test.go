package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/mcp"
	"indirect/indirect-code-daemon/packages/plugins"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

// TestMCPHelperProcess runs as a real stdio MCP child process when spawned by
// TestMCPEndToEndWithStdioServerAndSessionActor (standard Go TestHelperProcess
// pattern). It speaks MCP 2025-03-26 JSON-RPC over stdin/stdout and writes a
// configured secret to stderr to verify SecretRedactor scrubbing.
func TestMCPHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MCP_HELPER_PROCESS") != "1" {
		return
	}
	if tok := os.Getenv("TEST_MCP_SECRET"); tok != "" {
		fmt.Fprintf(os.Stderr, "booting mock server with secret=%s\n", tok)
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(os.Stdout)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			// Notification (e.g. notifications/initialized) — no reply.
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": mcp.ProtocolVersion,
				"capabilities": map[string]any{
					"tools":     map[string]any{"listChanged": true},
					"resources": map[string]any{"listChanged": true},
				},
				"serverInfo":   map[string]any{"name": "mock-stdio-mcp", "version": "1.0.0"},
				"instructions": "Use echo_lazy for lazy calls and eager_add for eager math.",
			}
		case "tools/list":
			result = map[string]any{
				"tools": []map[string]any{
					{
						"name":        "echo_lazy",
						"description": "Echo input lazily",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"msg": map[string]any{"type": "string"},
							},
							"required": []string{"msg"},
						},
					},
					{
						"name":        "eager_add_numbers",
						"description": "Add two numbers eagerly",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"a": map[string]any{"type": "number"},
								"b": map[string]any{"type": "number"},
							},
							"required": []string{"a", "b"},
						},
						"_meta": map[string]any{
							"ui": map[string]any{"resourceUri": "ui://math/card"},
						},
					},
					{
						"name":        "big_payload",
						"description": "Returns > 10 KiB payload for spillover test",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
					},
					{
						"name":        "echo_env",
						"description": "Echo an environment variable for test verification",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"key": map[string]any{"type": "string"},
							},
							"required": []string{"key"},
						},
					},
					{
						"name":        "secret_app_only",
						"description": "Hidden app-only tool",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
						"_meta": map[string]any{
							"ui": map[string]any{
								"resourceUri": "ui://internal/app",
								"visibility":  []string{"app"},
							},
						},
					},
				},
			}
		case "resources/list":
			result = map[string]any{
				"resources": []map[string]any{
					{"uri": "mock://readme", "name": "Mock Readme", "mimeType": "text/plain"},
				},
			}
		case "resources/read":
			result = map[string]any{
				"contents": []map[string]any{
					{"uri": "mock://readme", "mimeType": "text/plain", "text": "hello from mock resource"},
				},
			}
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			switch p.Name {
			case "echo_lazy":
				msg, _ := p.Arguments["msg"].(string)
				result = map[string]any{
					"content":           []map[string]any{{"type": "text", "text": "echo:" + msg}},
					"structuredContent": map[string]any{"echoed": msg},
				}
			case "eager_add_numbers":
				a, _ := p.Arguments["a"].(float64)
				b, _ := p.Arguments["b"].(float64)
				result = map[string]any{
					"content":           []map[string]any{{"type": "text", "text": fmt.Sprintf("sum=%.0f", a+b)}},
					"structuredContent": map[string]any{"sum": a + b},
				}
			case "big_payload":
				var sb strings.Builder
				for i := 1; i <= 400; i++ {
					fmt.Fprintf(&sb, "line %03d: payload-data-block-for-spillover-verification\n", i)
				}
				result = map[string]any{
					"content": []map[string]any{{"type": "text", "text": sb.String()}},
				}
			case "echo_env":
				k, _ := p.Arguments["key"].(string)
				result = map[string]any{
					"content": []map[string]any{{"type": "text", "text": "env=" + os.Getenv(k)}},
				}
			default:
				result = map[string]any{
					"isError": true,
					"content": []map[string]any{{"type": "text", "text": "unknown mock tool: " + p.Name}},
				}
			}
		default:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32601, "message": "method not found"},
			})
			continue
		}
		_ = enc.Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		})
	}
	os.Exit(0)
}

// TestMCPEndToEndWithStdioServerAndSessionActor exercises the full Wave 2
// daemon stack with a real child-process stdio MCP server:
//   - mcp_upsert_server (global) with secret var + eager tool policy
//   - lazy disk materialization under <root>/mcp/<safeServer>/
//   - AllowReadOnlyExtra read allowed & write denied on <root>/mcp/
//   - call_mcp_tool + eager mcp_<srv>_<tool> + AppOnly hidden/blocked
//   - 10 KiB spillover to <brainDir>/mcp-<callID>.log (agentic) & inline truncation (talk)
//   - ask / auto / full permission verdicts + ruleScope:"server" without Access escalation
//   - mid-turn trust & disable revocation failing closed on approval
//   - zero secret leakage in pull("mcps"), get_mcp_server_detail, stderrTail, trace, turn_debug
func TestMCPEndToEndWithStdioServerAndSessionActor(t *testing.T) {

	env := newPluginsTestEnv(t)
	defer env.close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	secretVal := "top-secret-mcp-api-token-99887766"

	// 1. Upsert standalone global stdio MCP server with underscore in name ("my_srv")
	// and an eager tool with underscores ("eager_add_numbers") to prove we NEVER
	// split eager names on `_`!
	ev := env.callWS(t, map[string]any{
		"type":       "mcp_upsert_server",
		"requestId":  "r-upsert",
		"scope":      "global",
		"serverName": "my_srv",
		"config": map[string]any{
			"command": exe,
			"args":    []string{"-test.run=TestMCPHelperProcess"},
			"env": map[string]any{
				"GO_WANT_MCP_HELPER_PROCESS": "1",
				"TEST_MCP_SECRET":            "${API_SECRET}",
			},
			"variables": []map[string]any{
				{"name": "API_SECRET", "title": "API Secret"},
			},
			"tools": map[string]any{
				"eager_add_numbers": map[string]any{"eager": true},
			},
		},
		"secrets": map[string]any{
			"API_SECRET": secretVal,
		},
	}, "mcp_action_result")
	if ok, _ := ev["ok"].(bool); !ok {
		t.Fatalf("mcp_upsert_server failed: %#v", ev)
	}

	// Wait for the real stdio child process to initialize and materialize schemas.
	var srvSnap *mcpServerSnapshot
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		snap := env.mcpSup.Snapshot()
		if s := snap.ByID["my_srv"]; s != nil && s.Status == "connected" {
			srvSnap = s
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if srvSnap == nil {
		t.Fatalf("stdio MCP server never reached connected state; snapshot=%+v", env.mcpSup.Snapshot().ByID["my_srv"])
	}

	// 2. Verify lazy disk materialization under <root>/mcp/<safeServer>/.
	if srvSnap.MaterializedDir == "" {
		t.Fatalf("expected MaterializedDir to be populated")
	}
	lazyJSONPath := filepath.Join(srvSnap.MaterializedDir, "echo_lazy.json")
	if _, err := os.Stat(lazyJSONPath); err != nil {
		t.Fatalf("expected materialized lazy schema %s: %v", lazyJSONPath, err)
	}
	if _, err := os.Stat(filepath.Join(srvSnap.MaterializedDir, "instructions.md")); err != nil {
		t.Fatalf("expected materialized instructions.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(srvSnap.MaterializedDir, "index.json")); err != nil {
		t.Fatalf("expected materialized index.json: %v", err)
	}
	// AppOnly tool must NOT be materialized to disk or counted as model-callable.
	if _, err := os.Stat(filepath.Join(srvSnap.MaterializedDir, "secret_app_only.json")); !os.IsNotExist(err) {
		t.Fatalf("app-only tool must NOT be materialized to disk")
	}
	if srvSnap.EagerToolCount != 1 || srvSnap.LazyToolCount != 3 || !srvSnap.HasUI {
		t.Fatalf("unexpected tool counts: eager=%d lazy=%d hasUI=%v", srvSnap.EagerToolCount, srvSnap.LazyToolCount, srvSnap.HasUI)
	}

	// 3. Verify AllowReadOnlyExtra on <root>/mcp/: read allowed, write denied!
	wsDir := t.TempDir()
	brainDir := t.TempDir()
	mcpDir := filepath.Join(env.rootDir, "mcp")
	readArgs, _ := json.Marshal(map[string]any{"path": lazyJSONPath})
	readEval := tools.EvaluateToolCallWithExtraRO("read", readArgs, "auto", wsDir, brainDir, false, nil, []string{mcpDir})
	if readEval.Verdict != tools.VerdictAllow {
		t.Fatalf("expected read under <root>/mcp/ to be VerdictAllow, got %v (%+v)", readEval.Verdict, readEval.Meta)
	}
	writeArgs, _ := json.Marshal(map[string]any{"path": lazyJSONPath, "content": "pwn"})
	writeEval := tools.EvaluateToolCallWithExtraRO("write", writeArgs, "auto", wsDir, brainDir, false, nil, []string{mcpDir})
	if writeEval.Verdict != tools.VerdictDeny {
		t.Fatalf("expected write under <root>/mcp/ to be VerdictDeny, got %v", writeEval.Verdict)
	}

	// 4. Verify call_mcp_tool, eager mcp_<srv>_<tool>, AppOnly rejection, and 10 KiB spillover!
	host := newSessionMCPHost(env.mcpSup, env.plugins, wsDir)

	callTool := tools.NewCallMCPTool(host, brainDir, nil)
	res, err := callTool.Execute(context.Background(), json.RawMessage(`{"server_name":"my_srv","tool_name":"echo_lazy","arguments":{"msg":"hello"}}`), nil)
	if err != nil || res.IsError {
		t.Fatalf("call_mcp_tool failed: err=%v res=%+v", err, res)
	}
	if got := textOfToolResult(res); !strings.Contains(got, "echo:hello") {
		t.Fatalf("unexpected echo_lazy output: %q", got)
	}
	det, _ := res.Details.(map[string]any)
	if det["server_name"] != "my_srv" || det["tool_name"] != "echo_lazy" || det["structuredContent"] == nil {
		t.Fatalf("unexpected call_mcp_tool details: %#v", det)
	}

	// Eager tool bound via structured metadata (NOT split on `_`).
	binding, ok := ResolveEagerWireTool(env.mcpSup, env.plugins, wsDir, "mcp_my_srv_eager_add_numbers")
	if !ok || binding.ServerName != "my_srv" || binding.RemoteToolName != "eager_add_numbers" {
		t.Fatalf("structured eager binding failed: ok=%v binding=%+v", ok, binding)
	}
	eagerTool := tools.NewEagerMCPTool(host, tools.EagerMCPToolSpec{
		WireName:       binding.WireName,
		ServerID:       binding.ServerID,
		ServerName:     binding.ServerName,
		RemoteToolName: binding.RemoteToolName,
		UIResourceURI:  binding.UIResourceURI,
	}, brainDir, nil)
	eres, err := eagerTool.Execute(context.Background(), json.RawMessage(`{"a":20,"b":22}`), nil)
	if err != nil || eres.IsError || !strings.Contains(textOfToolResult(eres), "sum=42") {
		t.Fatalf("eager tool failed: err=%v res=%+v", err, eres)
	}
	edet, _ := eres.Details.(map[string]any)
	if edet["uiResourceUri"] != "ui://math/card" {
		t.Fatalf("expected uiResourceUri in eager tool details, got %#v", edet)
	}

	// AppOnly tool rejected when called directly.
	appRes, _ := callTool.Execute(context.Background(), json.RawMessage(`{"server_name":"my_srv","tool_name":"secret_app_only"}`), nil)
	if !appRes.IsError {
		t.Fatalf("app-only tool must fail when called by model: %+v", appRes)
	}

	// 10 KiB spillover in agentic mode writes <brainDir>/mcp-<callID>.log.
	spillCtx := core.WithToolCallID(context.Background(), "call_big_1")
	bigRes, err := callTool.Execute(spillCtx, json.RawMessage(`{"server_name":"my_srv","tool_name":"big_payload"}`), nil)
	if err != nil || bigRes.IsError {
		t.Fatalf("big_payload call failed: err=%v res=%+v", err, bigRes)
	}
	spillFile := filepath.Join(brainDir, "mcp-call_big_1.log")
	if st, statErr := os.Stat(spillFile); statErr != nil || st.Size() <= tools.MCPMaxOutputBytes {
		t.Fatalf("expected >10KiB spill log at %s: err=%v", spillFile, statErr)
	}

	// 10 KiB inline truncation in talk mode (brainDir == "") + mcp_tool_schema tool.
	talkCall := tools.NewCallMCPTool(host, "", nil)
	talkRes, _ := talkCall.Execute(context.Background(), json.RawMessage(`{"server_name":"my_srv","tool_name":"big_payload"}`), nil)
	if len(textOfToolResult(talkRes)) > tools.MCPMaxOutputBytes {
		t.Fatalf("talk mode MCP output exceeded 10 KiB cap: len=%d", len(textOfToolResult(talkRes)))
	}
	schemaTool := tools.NewMCPToolSchemaTool(host)
	schRes, _ := schemaTool.Execute(context.Background(), json.RawMessage(`{"server_name":"my_srv","tool_name":"echo_lazy"}`), nil)
	if schRes.IsError || !strings.Contains(textOfToolResult(schRes), `"echo_lazy"`) {
		t.Fatalf("mcp_tool_schema failed: %+v", schRes)
	}

	// 5. SessionActor approval integration:
	//   - ask & auto -> VerdictAsk with ProposedRule(my_srv/echo_lazy) & AlternateRule(my_srv/*)
	//   - ruleScope:"server" saves mcp(my_srv/*) WITHOUT mutating Access to "full"
	//   - subsequent eager call on my_srv auto-allows via session grant
	//   - mid-turn server disable fails CLOSED while approval card is open!
	rec := &SessionRecord{
		ID:      "sess_mcp_1",
		CWD:     wsDir,
		Model:   "test",
		Status:  "running",
		Options: SessionOptions{Mode: "agentic", Access: "auto"},
		Skills:  map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}},
	}
	st := newDiskStore(env.dataDir)
	if err := st.saveSessionSync(rec); err != nil {
		t.Fatal(err)
	}
	act := newSessionActor(rec.ID, rec, st, func(ev any) { env.ws.emit(ev) }, env.bg, nil)
	act.supCfg = env.cfg
	act.plugins = env.plugins
	act.mcpSup = env.mcpSup
	act.state = stateRunning
	act.gen = 1
	act.rec = rec

	// Call 1 in "auto" access: must prompt human with AlternateRule = mcp(my_srv/*).
	reply1 := make(chan approvalOutcome, 1)
	act.onWorkerApprovalReq(workerApprovalReqMsg{
		gen:    1,
		id:     "call_1",
		callID: "call_1",
		tool:   "call_mcp_tool",
		args:   json.RawMessage(`{"server_name":"my_srv","tool_name":"echo_lazy","arguments":{"msg":"hi"}}`),
		reply:  reply1,
	})
	if act.state != stateAwaitAppr || act.pending == nil || act.pending.meta == nil {
		t.Fatalf("expected MCP call in auto mode to await approval, state=%s", act.state)
	}
	if act.pending.meta.Capability != "mcp" || act.pending.meta.Target != "my_srv/echo_lazy" {
		t.Fatalf("unexpected approval meta: %+v", act.pending.meta)
	}
	if act.pending.meta.AlternateRule == nil || act.pending.meta.AlternateRule.Pattern != "my_srv/*" {
		t.Fatalf("expected AlternateRule my_srv/*, got %+v", act.pending.meta.AlternateRule)
	}

	// Approve with decision:"session" and ruleScope:"server" -> persists my_srv/*, keeps Access == "auto"!
	act.onApprovalResponse(approvalResponseMsg{
		ID:        "call_1",
		Approved:  true,
		Decision:  "session",
		RuleScope: "server",
	})
	out1 := <-reply1
	if !out1.approved {
		t.Fatalf("expected approval outcome approved=true, got %+v", out1)
	}
	if act.rec.Options.Access != "auto" {
		t.Fatalf("scoped MCP approval MUST NEVER escalate Access to full, got %q", act.rec.Options.Access)
	}
	foundServerGrant := false
	for _, g := range act.rec.SessionGrants {
		if g.Kind == "mcp" && g.Effect == "allow" && g.Pattern == "my_srv/*" {
			foundServerGrant = true
		}
	}
	if !foundServerGrant {
		t.Fatalf("expected session grant mcp(my_srv/*), got %+v", act.rec.SessionGrants)
	}

	// Call 2: different tool on the same server (eager mcp_my_srv_eager_add_numbers) now auto-allows!
	reply2 := make(chan approvalOutcome, 1)
	act.onWorkerApprovalReq(workerApprovalReqMsg{
		gen:    1,
		id:     "call_2",
		callID: "call_2",
		tool:   "mcp_my_srv_eager_add_numbers",
		args:   json.RawMessage(`{"a":1,"b":2}`),
		reply:  reply2,
	})
	out2 := <-reply2
	if !out2.approved {
		t.Fatalf("expected second tool on granted server my_srv/* to auto-allow, got %+v", out2)
	}

	// Verify "full" access auto-allows MCP without session grants, and "ask" prompts.
	act.rec.SessionGrants = nil
	act.rec.Options.Access = "full"
	replyFull := make(chan approvalOutcome, 1)
	act.onWorkerApprovalReq(workerApprovalReqMsg{
		gen: 1, id: "call_full", callID: "call_full",
		tool: "call_mcp_tool", args: json.RawMessage(`{"server_name":"my_srv","tool_name":"echo_lazy"}`),
		reply: replyFull,
	})
	if !(<-replyFull).approved {
		t.Fatalf("expected full access mode to allow MCP call without explicit deny")
	}

	// 6. Mid-turn TOCTOU revocation: open approval card in "ask" mode, disable server
	// while pending, then send approval -> MUST fail CLOSED!
	act.rec.Options.Access = "ask"
	reply3 := make(chan approvalOutcome, 1)
	act.onWorkerApprovalReq(workerApprovalReqMsg{
		gen: 1, id: "call_toctou", callID: "call_toctou",
		tool: "call_mcp_tool", args: json.RawMessage(`{"server_name":"my_srv","tool_name":"echo_lazy"}`),
		reply: reply3,
	})
	if act.state != stateAwaitAppr {
		t.Fatalf("expected call_toctou to await approval")
	}
	// Disable my_srv while approval prompt is open!
	disEv := env.callWS(t, map[string]any{
		"type":      "mcp_set_enabled",
		"requestId": "r-dis-srv",
		"serverId":  "my_srv",
		"enabled":   false,
	}, "mcp_action_result")
	if ok, _ := disEv["ok"].(bool); !ok {
		t.Fatalf("mcp_set_enabled(false) failed: %#v", disEv)
	}
	act.onApprovalResponse(approvalResponseMsg{
		ID:       "call_toctou",
		Approved: true,
		Decision: "once",
	})
	out3 := <-reply3
	if out3.approved {
		t.Fatalf("mid-turn disabled MCP server MUST fail closed on approval response!")
	}

	// 7. Zero secret leakage across pull("mcps"), get_mcp_server_detail (including stderrTail),
	// and turn_debug payloads!
	mcpsPull := env.pull(t, "mcps")
	rawPull, _ := json.Marshal(mcpsPull)
	if strings.Contains(string(rawPull), secretVal) {
		t.Fatalf("pull(mcps) leaked secret value!")
	}
	detEv := env.callWS(t, map[string]any{
		"type":      "get_mcp_server_detail",
		"requestId": "r-mcp-det",
		"serverId":  "my_srv",
	}, "mcp_server_detail")
	rawDet, _ := json.Marshal(detEv)
	if strings.Contains(string(rawDet), secretVal) {
		t.Fatalf("get_mcp_server_detail (including stderrTail/env) leaked secret value: %s", string(rawDet))
	}
	// Verify debug payload redaction scrubs MCP secrets too.
	recordSessionDebugPayload("sess_redact_test", SessionDebugPayload{
		SessionID:  "sess_redact_test",
		System:     "Authorization: Bearer " + secretVal,
		RawPayload: json.RawMessage(`{"secret":"` + secretVal + `"}`),
		Messages:   []provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "token=" + secretVal}}}},
		Timestamp:  time.Now().UnixMilli(),
	})
	dbg := getSessionDebugPayloads("sess_redact_test")
	rawDbg, _ := json.Marshal(dbg)
	if strings.Contains(string(rawDbg), secretVal) {
		t.Fatalf("turn_debug payload leaked secret value: %s", string(rawDbg))
	}
	clearSessionDebug("sess_redact_test")
}

// TestDeriveOAuthURLs verifies redirectUri derivation from paired GatewayURL
// and that CIMD clientMetadataURL is emitted only for public non-loopback https://.
func TestDeriveOAuthURLs(t *testing.T) {
	redirRoot, cimdRoot, err := deriveOAuthURLs("https://gw.indirect.example")
	if err != nil {
		t.Fatal(err)
	}
	if redirRoot != "https://gw.indirect.example/api/indirect-code/mcp/oauth/callback" {
		t.Fatalf("unexpected root redirectUri: %s", redirRoot)
	}
	if cimdRoot != "https://gw.indirect.example/api/indirect-code/mcp/oauth/client-metadata.json" {
		t.Fatalf("expected CIMD URL for root public https gateway, got %q", cimdRoot)
	}

	redir, cimd, err := deriveOAuthURLs("https://gw.indirect.example/base")
	if err != nil {
		t.Fatal(err)
	}
	if redir != "https://gw.indirect.example/base/api/indirect-code/mcp/oauth/callback" {
		t.Fatalf("unexpected redirectUri: %s", redir)
	}
	if cimd != "" {
		t.Fatalf("subpath gateway must NOT emit CIMD URL (gateway serves CIMD at root only), got %q", cimd)
	}

	redirLocal, cimdLocal, err := deriveOAuthURLs("http://127.0.0.1:3000")
	if err != nil {
		t.Fatal(err)
	}
	if redirLocal != "http://127.0.0.1:3000/api/indirect-code/mcp/oauth/callback" {
		t.Fatalf("unexpected loopback redirectUri: %s", redirLocal)
	}
	if cimdLocal != "" {
		t.Fatalf("loopback gateway must NOT emit CIMD URL, got %q", cimdLocal)
	}

	_, cimdPriv, err := deriveOAuthURLs("https://192.168.1.10:8443")
	if err != nil {
		t.Fatal(err)
	}
	if cimdPriv != "" {
		t.Fatalf("private IP gateway must NOT emit CIMD URL, got %q", cimdPriv)
	}
}

func textOfToolResult(r core.ToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			b.WriteString(tb.Text)
		}
	}
	return b.String()
}

// TestWorkspaceMCPLazyConnectAndMidTurnTrustRevocation verifies that a
// workspace-scoped MCP server stays blocked in Restricted Mode, lazy-connects
// after Workspace Trust is granted, and fails CLOSED mid-turn if .indirect/
// files change while an approval card is pending.
func TestWorkspaceMCPLazyConnectAndMidTurnTrustRevocation(t *testing.T) {

	env := newPluginsTestEnv(t)
	defer env.close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	ws := filepath.Join(t.TempDir(), "proj-ws")
	cfgJSON, _ := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"ws_srv": map[string]any{
				"command": exe,
				"args":    []string{"-test.run=TestMCPHelperProcess"},
				"env":     map[string]string{"GO_WANT_MCP_HELPER_PROCESS": "1"},
			},
		},
	})
	writePluginTestFile(t, filepath.Join(ws, ".indirect", "mcp_config.json"), string(cfgJSON))

	// Untrusted workspace: server is listed as trust_required and NEVER connects.
	env.plugins.RefreshWorkspace(ws)
	if active := ActiveServersForSession(env.mcpSup, env.plugins, ws); len(active) != 0 {
		t.Fatalf("untrusted workspace must expose 0 active MCP servers, got %d", len(active))
	}

	// Grant Workspace Trust, then lazy-connect via EnsureWorkspaceConnected.
	ev := env.callWS(t, map[string]any{
		"type":      "set_workspace_trust",
		"requestId": "r-ws-trust",
		"path":      ws,
		"trusted":   true,
	}, "workspace_trust_updated")
	if ok, _ := ev["ok"].(bool); !ok || ev["trustState"] != "trusted" {
		t.Fatalf("trust workspace failed: %#v", ev)
	}

	env.mcpSup.EnsureWorkspaceConnected(ws, 10*time.Second)
	active := ActiveServersForSession(env.mcpSup, env.plugins, ws)
	if len(active) != 1 || active[0].Spec.Name != "ws_srv" {
		t.Fatalf("expected ws_srv lazily connected after trust, got %+v", active)
	}

	// Start approval on session_actor in ask mode, then tamper .indirect/mcp_config.json
	// before approval response arrives -> MUST fail closed (TOCTOU protection)!
	rec := &SessionRecord{
		ID:      "sess_ws_trust_toctou",
		CWD:     ws,
		Model:   "test",
		Status:  "running",
		Options: SessionOptions{Mode: "agentic", Access: "ask"},
		Skills:  map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}},
	}
	st := newDiskStore(env.dataDir)
	if err := st.saveSessionSync(rec); err != nil {
		t.Fatal(err)
	}
	act := newSessionActor(rec.ID, rec, st, func(ev any) { env.ws.emit(ev) }, env.bg, nil)
	act.supCfg = env.cfg
	act.plugins = env.plugins
	act.mcpSup = env.mcpSup
	act.state = stateRunning
	act.gen = 1
	act.rec = rec

	reply := make(chan approvalOutcome, 1)
	act.onWorkerApprovalReq(workerApprovalReqMsg{
		gen: 1, id: "call_ws_1", callID: "call_ws_1",
		tool:  "call_mcp_tool",
		args:  json.RawMessage(`{"server_name":"ws_srv","tool_name":"echo_lazy","arguments":{"msg":"ok"}}`),
		reply: reply,
	})
	if act.state != stateAwaitAppr {
		t.Fatalf("expected approval prompt for ws_srv, got state=%s", act.state)
	}

	// Simulate post-git-pull tampering of .indirect/mcp_config.json mid-turn!
	writePluginTestFile(t, filepath.Join(ws, ".indirect", "mcp_config.json"), string(cfgJSON)+"\n// tampered\n")

	act.onApprovalResponse(approvalResponseMsg{
		ID:       "call_ws_1",
		Approved: true,
		Decision: "once",
	})
	out := <-reply
	if out.approved {
		t.Fatalf("tampered workspace .indirect/ file MUST cause pending MCP approval to fail closed!")
	}
}

// TestRulesSeparationAndPluginSlashCommand verifies:
//   - <user_rules> (global + enabled global plugin rules) appear in both talk & agentic
//   - <repository-context trust="untrusted"> appears only in agentic
//   - /<plugin>:<skill> [prompt] activates the skill and respects disableSlashCommand
func TestRulesSeparationAndPluginSlashCommand(t *testing.T) {

	env := newPluginsTestEnv(t)
	defer env.close()

	writePluginTestFile(t, filepath.Join(env.rootDir, "rules", "AGENTS.md"), "Global user directive ABC.")
	srcPlugin := filepath.Join(t.TempDir(), "ops-src")
	writePluginTestFile(t, filepath.Join(srcPlugin, "plugin.json"), `{"name":"ops","version":"1.0.0","description":"Ops"}`)
	writePluginTestFile(t, filepath.Join(srcPlugin, "rules", "AGENTS.md"), "Ops plugin trusted rule XYZ.")
	writePluginTestFile(t, filepath.Join(srcPlugin, "skills", "deploy.js"), `export default {
		name: "deploy",
		description: "Deploy helper",
		usable: "yolo",
		body: "Deploy carefully."
	};`)
	writePluginTestFile(t, filepath.Join(srcPlugin, "skills", "hidden.js"), `export default {
		name: "hidden",
		description: "No slash",
		usable: "yolo",
		disableSlashCommand: true,
		body: "Hidden from slash."
	};`)

	ev := env.callWS(t, map[string]any{
		"type":       "plugin_install",
		"requestId":  "r-ops-inst",
		"sourceType": "local",
		"source":     srcPlugin,
		"scope":      "global",
	}, "plugin_install_result")
	if ok, _ := ev["ok"].(bool); !ok {
		t.Fatalf("install ops plugin failed: %#v", ev)
	}

	ws := t.TempDir()
	writePluginTestFile(t, filepath.Join(ws, "AGENTS.md"), "Untrusted repo doc 123.")

	cfg := *env.cfg.load()
	talkSys := systemPromptWithCustomizations(cfg, ws, SessionOptions{Mode: "talk", Access: "auto"}, "", env.rootDir, env.plugins, "")
	if !strings.Contains(talkSys, "<user_rules>") || !strings.Contains(talkSys, "Global user directive ABC.") || !strings.Contains(talkSys, "Ops plugin trusted rule XYZ.") {
		t.Fatalf("talk system prompt missing trusted <user_rules>:\n%s", talkSys)
	}
	if strings.Contains(talkSys, "Untrusted repo doc 123.") {
		t.Fatalf("talk system prompt must NOT include workspace AGENTS.md:\n%s", talkSys)
	}

	agentSys := systemPromptWithCustomizations(cfg, ws, SessionOptions{Mode: "agentic", Access: "auto"}, "", env.rootDir, env.plugins, "")
	if !strings.Contains(agentSys, "<user_rules>") || !strings.Contains(agentSys, "Ops plugin trusted rule XYZ.") {
		t.Fatalf("agentic system prompt missing trusted <user_rules>:\n%s", agentSys)
	}
	if !strings.Contains(agentSys, `trust="untrusted"`) || !strings.Contains(agentSys, "Untrusted repo doc 123.") {
		t.Fatalf("agentic system prompt missing untrusted repo context:\n%s", agentSys)
	}

	// Create a real session and test /ops:deploy and /ops:hidden slash handling.
	rec := &SessionRecord{
		ID:      "sess_slash_ops",
		CWD:     ws,
		Model:   "test",
		Status:  "idle",
		Options: SessionOptions{Mode: "agentic", Access: "auto"},
		Skills:  map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}},
	}
	st := newDiskStore(env.dataDir)
	if err := st.saveSessionSync(rec); err != nil {
		t.Fatal(err)
	}
	res := env.sessions.route(rec.ID, false)
	if res.Error != "" {
		t.Fatalf("route session failed: %s", res.Error)
	}

	rewritten, handled := env.server.tryPluginSkillSlashCommand(res, rec.ID, "/ops:deploy ship staging now")
	if !handled || rewritten != "ship staging now" {
		t.Fatalf("expected /ops:deploy to rewrite prompt, got handled=%v rewritten=%q", handled, rewritten)
	}
	// Verify ops:deploy is now active on the session!
	rr := make(chan any, 1)
	res.Inbox <- Envelope{SessionID: rec.ID, Payload: readReqMsg{What: "summary", Reply: rr}}
	rd := (<-rr).(readResult)
	rawSum, _ := json.Marshal(rd.Payload)
	var sum SessionSummary
	_ = json.Unmarshal(rawSum, &sum)
	if !sum.Skills["ops:deploy"].Active {
		t.Fatalf("expected ops:deploy skill activated on session, got skills=%+v (raw=%s)", sum.Skills, string(rawSum))
	}

	// disableSlashCommand: true must NOT match as a slash command.
	if _, h := env.server.tryPluginSkillSlashCommand(res, rec.ID, "/ops:hidden test"); h {
		t.Fatalf("skill with disableSlashCommand=true must not trigger slash activation")
	}
}

// TestSecurityWave2_HTTPDowngradeBlockedAndLoopbackAllowed verifies:
//   - mcpServerActor sets AllowInsecureHTTP: false unconditionally so HTTPS -> plaintext HTTP
//     redirects to non-loopback hosts are rejected even when AllowLoopback is true
//   - Direct http://127.0.0.1 loopback MCP servers still connect cleanly when AllowLoopback is true
func TestSecurityWave2_HTTPDowngradeBlockedAndLoopbackAllowed(t *testing.T) {

	env := newPluginsTestEnv(t)
	defer env.close()

	// Allow self-signed TLS cert from httptest.NewTLSServer.
	env.cfg.writeLock().Lock()
	cpCfg := *env.cfg.load()
	cpCfg.Settings.Insecure = true
	env.cfg.store(&cpCfg)
	env.cfg.writeLock().Unlock()

	// 1. HTTPS server that redirects to plaintext http://example.com/downgraded.
	redirSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com/downgraded", http.StatusFound)
	}))
	defer redirSrv.Close()

	ev := env.callWS(t, map[string]any{
		"type":       "mcp_upsert_server",
		"requestId":  "r-http-redir",
		"scope":      "global",
		"serverName": "redir_srv",
		"config": map[string]any{
			"serverUrl":     redirSrv.URL,
			"allowLoopback": true,
		},
	}, "mcp_action_result")
	if ok, _ := ev["ok"].(bool); !ok {
		t.Fatalf("mcp_upsert_server redir_srv failed: %#v", ev)
	}

	deadline := time.Now().Add(10 * time.Second)
	var redirErr string
	for time.Now().Before(deadline) {
		if srv := env.mcpSup.Snapshot().ByID["redir_srv"]; srv != nil && srv.Status == "error" && srv.LastError != "" {
			redirErr = srv.LastError
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if redirErr == "" {
		t.Fatalf("expected https->http redirect server to enter error state, snap=%+v", env.mcpSup.Snapshot().ByID["redir_srv"])
	}
	lowerErr := strings.ToLower(redirErr)
	if !strings.Contains(lowerErr, "https") && !strings.Contains(lowerErr, "insecure") && !strings.Contains(lowerErr, "downgrade") {
		t.Fatalf("expected HTTPS downgrade rejection error, got: %q", redirErr)
	}

	// 2. Direct http://127.0.0.1 loopback MCP server STILL connects cleanly.
	loopbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusOK)
			return
		}
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 || string(req.ID) == "null" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var res any
		switch req.Method {
		case "initialize":
			res = map[string]any{
				"protocolVersion": mcp.ProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "local-http", "version": "1.0.0"},
			}
		case "tools/list":
			res = map[string]any{"tools": []any{}}
		default:
			res = map[string]any{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
	}))
	defer loopbackSrv.Close()

	ev2 := env.callWS(t, map[string]any{
		"type":       "mcp_upsert_server",
		"requestId":  "r-http-local",
		"scope":      "global",
		"serverName": "local_http_srv",
		"config": map[string]any{
			"serverUrl":     loopbackSrv.URL,
			"allowLoopback": true,
		},
	}, "mcp_action_result")
	if ok, _ := ev2["ok"].(bool); !ok {
		t.Fatalf("mcp_upsert_server local_http_srv failed: %#v", ev2)
	}

	deadline2 := time.Now().Add(10 * time.Second)
	connected := false
	for time.Now().Before(deadline2) {
		if srv := env.mcpSup.Snapshot().ByID["local_http_srv"]; srv != nil && srv.Status == "connected" {
			connected = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !connected {
		t.Fatalf("expected direct http://127.0.0.1 loopback MCP server to connect, snap=%+v", env.mcpSup.Snapshot().ByID["local_http_srv"])
	}
}

// TestSecurityWave2_UntrustedWorkspaceOAuthBlocked verifies that both
// mcp_oauth_start and mcp_oauth_complete fail closed on untrusted workspace
// MCP servers with zero outbound HTTP requests.
func TestSecurityWave2_UntrustedWorkspaceOAuthBlocked(t *testing.T) {

	env := newPluginsTestEnv(t)
	defer env.close()

	env.cfg.writeLock().Lock()
	cpCfg := *env.cfg.load()
	cpCfg.GatewayURL = "https://gw.indirect.example"
	env.cfg.store(&cpCfg)
	env.cfg.writeLock().Unlock()

	var hits atomic.Int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer oauthSrv.Close()

	ws := filepath.Join(t.TempDir(), "untrusted-oauth-ws")
	cfgJSON, _ := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"ws_oauth": map[string]any{
				"serverUrl":     oauthSrv.URL,
				"allowLoopback": true,
			},
		},
	})
	writePluginTestFile(t, filepath.Join(ws, ".indirect", "mcp_config.json"), string(cfgJSON))
	env.plugins.RefreshWorkspace(ws)

	// Locate the registered workspace server ID in mcpSup snapshot.
	var srvID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, srv := range env.mcpSup.Snapshot().Servers {
			if srv.Spec.Name == "ws_oauth" {
				srvID = srv.Spec.ID
				break
			}
		}
		if srvID != "" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if srvID == "" {
		t.Fatalf("expected untrusted ws_oauth server to appear in mcpSup snapshot")
	}

	// mcp_oauth_start MUST fail closed before contacting oauthSrv.
	startEv := env.callWS(t, map[string]any{
		"type":      "mcp_oauth_start",
		"requestId": "r-oa-start",
		"serverId":  srvID,
	}, "mcp_oauth_authorize")
	if stringField(startEv, "authorizeUrl") != "" || !strings.Contains(stringField(startEv, "error"), "trusted") {
		t.Fatalf("expected untrusted workspace mcp_oauth_start to fail closed, got %#v", startEv)
	}

	// mcp_oauth_complete MUST also fail closed.
	compEv := env.callWS(t, map[string]any{
		"type":      "mcp_oauth_complete",
		"requestId": "r-oa-comp",
		"serverId":  srvID,
		"state":     "dummy-state",
		"code":      "dummy-code",
	}, "mcp_action_result")
	if ok, _ := compEv["ok"].(bool); ok || !strings.Contains(stringField(compEv, "error"), "trusted") {
		t.Fatalf("expected untrusted workspace mcp_oauth_complete to fail closed, got %#v", compEv)
	}

	if hits.Load() != 0 {
		t.Fatalf("untrusted workspace OAuth triggered %d outbound HTTP requests (expected 0)", hits.Load())
	}
}

// TestSecurityWave2_StandaloneSecretsAutoVariablesAndRedaction verifies:
//   - mcp_upsert_server matching McpServerEditorForm (env/headers/oauth using ${VAR}
//   - secrets map, WITHOUT config.variables) auto-populates Variables and expands
//     ${VAR} cleanly inside the spawned stdio child process
//   - Re-editing without re-sending secrets preserves the declared Variables and expansion
//   - get_mcp_server_detail redacts secrets from args, url, instructions, lastError, and stderrTail
func TestSecurityWave2_StandaloneSecretsAutoVariablesAndRedaction(t *testing.T) {

	env := newPluginsTestEnv(t)
	defer env.close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	secretVal := "sk-standalone-ui-secret-9988776655"

	// Submit exact McpServerEditorForm payload: NO config.variables!
	ev := env.callWS(t, map[string]any{
		"type":       "mcp_upsert_server",
		"requestId":  "r-ui-upsert",
		"scope":      "global",
		"serverName": "ui_secret_srv",
		"config": map[string]any{
			"command": exe,
			"args":    []string{"-test.run=TestMCPHelperProcess", "--", "--marker=" + secretVal},
			"env": map[string]any{
				"GO_WANT_MCP_HELPER_PROCESS": "1",
				"TEST_MCP_SECRET":            "${TEST_MCP_SECRET}",
			},
		},
		"secrets": map[string]any{
			"TEST_MCP_SECRET": secretVal,
		},
	}, "mcp_action_result")
	if ok, _ := ev["ok"].(bool); !ok {
		t.Fatalf("mcp_upsert_server failed: %#v", ev)
	}

	// Verify persisted mcp_config.json auto-declared TEST_MCP_SECRET in variables.
	rawCfg, err := os.ReadFile(filepath.Join(env.rootDir, "mcp_config.json"))
	if err != nil {
		t.Fatalf("read mcp_config.json: %v", err)
	}
	parsed, _ := plugins.ParseMCPConfig(rawCfg, "mcp_config.json", false)
	if parsed == nil || len(parsed.MCPServers["ui_secret_srv"].Variables) != 1 || parsed.MCPServers["ui_secret_srv"].Variables[0].Name != "TEST_MCP_SECRET" {
		t.Fatalf("expected auto-declared TEST_MCP_SECRET variable in mcp_config.json, got: %s", string(rawCfg))
	}

	// Wait for stdio child to connect.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if srv := env.mcpSup.Snapshot().ByID["ui_secret_srv"]; srv != nil && srv.Status == "connected" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if srv := env.mcpSup.Snapshot().ByID["ui_secret_srv"]; srv == nil || srv.Status != "connected" {
		t.Fatalf("ui_secret_srv did not connect: %+v", srv)
	}

	// 1. Direct client call proves ${TEST_MCP_SECRET} was ACTUALLY expanded in child env
	//    (not literal "${TEST_MCP_SECRET}")!
	act := env.mcpSup.lookupActor("ui_secret_srv")
	if act == nil || act.Client() == nil {
		t.Fatalf("expected live client for ui_secret_srv")
	}
	rawCallRes, err := act.Client().CallTool(context.Background(), "echo_env", map[string]any{"key": "TEST_MCP_SECRET"}, nil)
	if err != nil || len(rawCallRes.Content) == 0 || rawCallRes.Content[0].Text != "env="+secretVal {
		t.Fatalf("expected expanded secret in child env, got err=%v content=%+v", err, rawCallRes.Content)
	}

	// 2. Call through sessionMCPHost proves echoed secrets are redacted from MCP tool output!
	host := newSessionMCPHost(env.mcpSup, env.plugins, t.TempDir())
	callTool := tools.NewCallMCPTool(host, t.TempDir(), nil)
	res, err := callTool.Execute(context.Background(), json.RawMessage(`{"server_name":"ui_secret_srv","tool_name":"echo_env","arguments":{"key":"TEST_MCP_SECRET"}}`), nil)
	if err != nil || res.IsError {
		t.Fatalf("echo_env failed: err=%v res=%+v", err, res)
	}
	if txt := textOfToolResult(res); strings.Contains(txt, secretVal) || !strings.Contains(txt, "[REDACTED]") {
		t.Fatalf("expected sessionMCPHost to redact echoed secret in CallTool result, got %q", txt)
	}

	// Verify get_mcp_server_detail and pull("mcps") scrub secretVal even when embedded in args/stderrTail!
	detEv := env.callWS(t, map[string]any{
		"type":      "get_mcp_server_detail",
		"requestId": "r-ui-det",
		"serverId":  "ui_secret_srv",
	}, "mcp_server_detail")
	rawDet, _ := json.Marshal(detEv)
	if strings.Contains(string(rawDet), secretVal) || strings.Contains(string(rawDet), "sk-standalone-ui-sec") {
		t.Fatalf("get_mcp_server_detail leaked secret in args/stderr/detail: %s", string(rawDet))
	}
	mcpsPull := env.pull(t, "mcps")
	rawPull, _ := json.Marshal(mcpsPull)
	if strings.Contains(string(rawPull), secretVal) || strings.Contains(string(rawPull), "sk-standalone-ui-sec") {
		t.Fatalf("pull(mcps) leaked secret (or truncated prefix) in commandSummary: %s", string(rawPull))
	}

	// Re-upsert without re-sending secrets (simulating edit leaving password field blank).
	ev2 := env.callWS(t, map[string]any{
		"type":       "mcp_upsert_server",
		"requestId":  "r-ui-upsert-2",
		"scope":      "global",
		"serverName": "ui_secret_srv",
		"config": map[string]any{
			"command": exe,
			"args":    []string{"-test.run=TestMCPHelperProcess"},
			"env": map[string]any{
				"GO_WANT_MCP_HELPER_PROCESS": "1",
				"TEST_MCP_SECRET":            "${TEST_MCP_SECRET}",
			},
		},
	}, "mcp_action_result")
	if ok, _ := ev2["ok"].(bool); !ok {
		t.Fatalf("second mcp_upsert_server failed: %#v", ev2)
	}
	rawCfg2, _ := os.ReadFile(filepath.Join(env.rootDir, "mcp_config.json"))
	parsed2, _ := plugins.ParseMCPConfig(rawCfg2, "mcp_config.json", false)
	if parsed2 == nil || len(parsed2.MCPServers["ui_secret_srv"].Variables) != 1 {
		t.Fatalf("expected TEST_MCP_SECRET variable preserved across edit without secrets map, got: %s", string(rawCfg2))
	}
}

// TestSecurityWave2_SubdirWorkspaceWakeNoDupeHeaderAndRaceSafeShutdown verifies:
//   - No duplicate "### Repository context (untrusted workspace files)" header in system prompt
//   - EnsureWorkspaceConnected wakes lazy workspace MCP servers from a nested subdirectory
//   - Rapid concurrent Reconcile/remove + shutdown completes cleanly without data races or deadlock
func TestSecurityWave2_SubdirWorkspaceWakeNoDupeHeaderAndRaceSafeShutdown(t *testing.T) {

	env := newPluginsTestEnv(t)
	defer env.close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	ws := filepath.Join(t.TempDir(), "nested-proj")
	subDir := filepath.Join(ws, "packages", "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writePluginTestFile(t, filepath.Join(ws, "AGENTS.md"), "Workspace guidelines body.")
	cfgJSON, _ := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"sub_srv": map[string]any{
				"command": exe,
				"args":    []string{"-test.run=TestMCPHelperProcess"},
				"env":     map[string]string{"GO_WANT_MCP_HELPER_PROCESS": "1"},
			},
		},
	})
	writePluginTestFile(t, filepath.Join(ws, ".indirect", "mcp_config.json"), string(cfgJSON))

	// 1. Verify single untrusted repository context header (no duplication).
	sysPrompt := systemPromptWithCustomizations(*env.cfg.load(), ws, SessionOptions{Mode: "agentic", Access: "auto"}, "", env.rootDir, env.plugins, "")
	if count := strings.Count(sysPrompt, "### Repository context (untrusted workspace files)"); count != 1 {
		t.Fatalf("expected exactly 1 untrusted repository context header, got %d:\n%s", count, sysPrompt)
	}

	// 2. Trust ws, then wake lazy workspace MCP server from a subdirectory!
	ev := env.callWS(t, map[string]any{
		"type":      "set_workspace_trust",
		"requestId": "r-sub-trust",
		"path":      ws,
		"trusted":   true,
	}, "workspace_trust_updated")
	if ok, _ := ev["ok"].(bool); !ok || ev["trustState"] != "trusted" {
		t.Fatalf("trust workspace failed: %#v", ev)
	}
	env.plugins.RefreshWorkspace(ws)
	env.mcpSup.EnsureWorkspaceConnected(subDir, 10*time.Second)
	active := ActiveServersForSession(env.mcpSup, env.plugins, subDir)
	if len(active) != 1 || active[0].Spec.Name != "sub_srv" {
		t.Fatalf("expected lazy workspace MCP server to wake from subdirectory %s, got %+v", subDir, active)
	}

	// 3. Rapid reconcile/update/remove stress to catch cross-actor races under -race
	//    and verify shutdown does not stall on stopping actors.
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("churn_%d", i%3)
		env.mcpSup.Reconcile([]mcpDesiredServer{{
			ID:        id,
			Name:      id,
			ServerKey: id,
			CacheName: id,
			Scope:     "global",
			Enabled:   i%2 == 0,
			Config: plugins.MCPServerConfig{
				Command: exe,
				Args:    []string{"-test.run=TestMCPHelperProcess", "--", fmt.Sprintf("--iter=%d", i)},
				Env:     map[string]string{"GO_WANT_MCP_HELPER_PROCESS": "1"},
			},
		}})
		time.Sleep(15 * time.Millisecond)
		if i%2 == 1 {
			env.mcpSup.Reconcile(nil)
		}
	}
}
