package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"indirect/indirect-code-daemon/packages/mcp"
)

type stubMCPHost struct {
	serverID   string
	serverName string
	callText   string
}

func (s *stubMCPHost) ResolveServerID(_ string) string { return s.serverID }

func (s *stubMCPHost) CallTool(_ context.Context, _, toolName string, _ any, _ func(string)) (MCPToolCallOutput, error) {
	return MCPToolCallOutput{
		ServerID:       s.serverID,
		ServerName:     s.serverName,
		RemoteToolName: toolName,
		Result: mcp.CallToolResult{
			Content: []mcp.ContentBlock{{Type: "text", Text: s.callText}},
		},
	}, nil
}

func (s *stubMCPHost) ListResources(_ context.Context, _ string) ([]mcp.Resource, string, error) {
	return nil, s.serverName, nil
}

func (s *stubMCPHost) ReadResource(_ context.Context, _, _ string) (mcp.ReadResourceResult, string, error) {
	return mcp.ReadResourceResult{}, s.serverName, nil
}

func (s *stubMCPHost) ToolSchema(_, toolName string) (MCPToolInfo, error) {
	return MCPToolInfo{
		ServerID:       s.serverID,
		ServerName:     s.serverName,
		RemoteToolName: toolName,
		BackgroundMode: "always",
		Enabled:        true,
	}, nil
}

func TestMCPBackgroundAlwaysWireKeysAndEmptyJobIDGuard(t *testing.T) {
	t.Parallel()

	host := &stubMCPHost{
		serverID:   "plugin:my-plug:srv",
		serverName: "my-plug_srv",
		callText:   "done",
	}
	spec := EagerMCPToolSpec{
		WireName:       "mcp_my_plug_srv_run",
		ServerID:       host.serverID,
		ServerName:     host.serverName,
		RemoteToolName: "run",
		BackgroundMode: "always",
	}

	// Normal background start must emit background_job_id, job_id, server_id, and human server_name.
	done := make(chan struct{})
	slowOK := func(kind, label string, proc BackgroundProcess) (string, string, func(string), func(string, bool, int)) {
		return "bg_42", "/tmp/bg_42.log", nil, func(string, bool, int) { close(done) }
	}
	tool := NewEagerMCPTool(host, spec, "", slowOK)
	res, err := tool.Execute(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	<-done
	det, _ := res.Details.(map[string]any)
	if det["background_job_id"] != "bg_42" || det["job_id"] != "bg_42" {
		t.Fatalf("expected both background_job_id and job_id = bg_42, got %+v", det)
	}
	if det["server_id"] != "plugin:my-plug:srv" {
		t.Fatalf("expected server_id=plugin:my-plug:srv, got %+v", det)
	}
	if det["server_name"] != "my-plug_srv" {
		t.Fatalf("expected human server_name=my-plug_srv, got %+v", det)
	}

	// Empty jobID from SlowHook must fail cleanly without detaching.
	slowEmpty := func(kind, label string, proc BackgroundProcess) (string, string, func(string), func(string, bool, int)) {
		return "", "", nil, nil
	}
	toolEmpty := NewEagerMCPTool(host, spec, "", slowEmpty)
	resEmpty, err := toolEmpty.Execute(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !resEmpty.IsError {
		t.Fatalf("expected error result when SlowHook returns empty jobID")
	}
}

func TestMCPSpillSetsSpilledBoolean(t *testing.T) {
	t.Parallel()

	brainDir := t.TempDir()
	host := &stubMCPHost{
		serverID:   "srv1",
		serverName: "srv1",
		callText:   strings.Repeat("A", MCPMaxOutputBytes+2048),
	}
	tool := NewEagerMCPTool(host, EagerMCPToolSpec{
		WireName:       "mcp_srv1_big",
		ServerID:       "srv1",
		ServerName:     "srv1",
		RemoteToolName: "big",
	}, brainDir, nil)
	res, err := tool.Execute(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	det, _ := res.Details.(map[string]any)
	if det["spill_path"] == "" || det["spill_path"] == nil {
		t.Fatalf("expected spill_path to be set, got %+v", det)
	}
	if spilled, ok := det["spilled"].(bool); !ok || !spilled {
		t.Fatalf("expected spilled=true alongside spill_path, got %+v", det)
	}
}

func TestExploreCloneSandboxPreservesExtraReadOnlyRoots(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	mcpDir := t.TempDir()
	schemaFile := filepath.Join(mcpDir, "srv", "tool.json")
	if err := os.MkdirAll(filepath.Dir(schemaFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(schemaFile, []byte(`{"name":"tool"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	parent := NewSandbox(ws)
	parent.AllowReadOnlyExtra(mcpDir)
	parent.SetInteractivePolicy("ask", nil)

	cloned := cloneReadOnlySandbox(parent, ws, "")
	if len(cloned.ReadOnlyExtraRoots()) == 0 {
		t.Fatalf("cloneReadOnlySandbox dropped extraReadOnlyRoots")
	}
	if !cloned.IsUnderReadOnlyExtra(schemaFile) {
		t.Fatalf("cloned explore sandbox lost IsUnderReadOnlyExtra for %s", schemaFile)
	}
	if err := cloned.CheckReadPath(schemaFile); err != nil {
		t.Fatalf("cloned explore sandbox blocked read of extraReadOnlyRoot file: %v", err)
	}
	if err := cloned.CheckPath(schemaFile); err == nil {
		t.Fatalf("cloned explore sandbox must still reject non-read path check on extraReadOnlyRoot")
	}

	ev := EvaluateToolCallWithExtraRO("read", json.RawMessage(`{"path":`+jsonQuote(schemaFile)+`}`), "ask", ws, "", true, nil, parent.ReadOnlyExtraRoots())
	if ev.Verdict != VerdictAllow {
		t.Fatalf("expected VerdictAllow for extraRO schema read in explore, got %v (%s)", ev.Verdict, ev.Meta.Reason)
	}
}
