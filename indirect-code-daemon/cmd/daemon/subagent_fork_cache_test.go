package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/provider"
)

func TestEffectiveRootSessionIDForSubagentsAndSwarmWorkers(t *testing.T) {
	t.Parallel()
	// 1. Regular root session uses its own actorID.
	if got := effectiveRootSessionID(workerSnapshot{}, "sess_main_1"); got != "sess_main_1" {
		t.Fatalf("main session CacheKey = %q, want sess_main_1", got)
	}
	// 2. Depth-1 / depth-2 subagent propagates RootSessionID.
	if got := effectiveRootSessionID(workerSnapshot{
		sessionKind:     SessionKindSubagent,
		parentSessionID: "sess_child_1",
		rootSessionID:   "sess_root_0",
	}, "sess_child_2"); got != "sess_root_0" {
		t.Fatalf("subagent CacheKey = %q, want sess_root_0", got)
	}
	// 3. Swarm worker propagates RootSessionID (coordinator ID) or falls back to SwarmID.
	if got := effectiveRootSessionID(workerSnapshot{
		sessionKind:   SessionKindSwarmWorker,
		rootSessionID: "sess_coord_1",
		swarmID:       "sess_coord_1",
	}, "sess_worker_1"); got != "sess_coord_1" {
		t.Fatalf("swarm worker CacheKey = %q, want sess_coord_1", got)
	}
	if got := effectiveRootSessionID(workerSnapshot{
		sessionKind: SessionKindSwarmWorker,
		swarmID:     "sess_coord_legacy",
	}, "sess_worker_2"); got != "sess_coord_legacy" {
		t.Fatalf("swarm worker legacy CacheKey = %q, want sess_coord_legacy", got)
	}
}

func TestInvokeSubagentForkClonesHistoryAndClosesInFlightToolCall(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st := newDiskStore(dir)

	parentID := "sess_parent_fork_test"
	childID := "sess_sa_forked_child_1"
	now := time.Now().UnixMilli()

	// Seed a parent session with 1 committed turn on disk AND a live mid-turn
	// assistant message carrying an in-flight invoke_subagent ToolCallBlock!
	turn1Msgs := []provider.Message{
		{
			ID:        "m1",
			Role:      provider.RoleUser,
			TurnIndex: 1,
			Time:      time.Now(),
			Content:   []provider.Content{provider.TextBlock{Text: "analyze the parser architecture"}},
		},
		{
			ID:        "m2",
			Role:      provider.RoleAssistant,
			TurnIndex: 1,
			Time:      time.Now(),
			Content:   []provider.Content{provider.TextBlock{Text: "I have read 20 files and mapped the parser."}},
		},
	}
	tws := buildTurnWritesFromRecord(&SessionRecord{Messages: turn1Msgs}, 0)
	if _, err := st.v2.AppendTurns(parentID, tws); err != nil {
		t.Fatalf("AppendTurns parent: %v", err)
	}

	parentRec := &SessionRecord{
		ID:         parentID,
		CWD:        dir,
		Title:      "Parent Session",
		Model:      "claude-sonnet-4-6",
		Status:     "running",
		TurnSeq:    2,
		TotalTurns: 2,
		TotalMsgs:  4,
		LastDate:   "2026-12-18",
		LastMode:   "agentic",
		Messages: append(cloneMessages(turn1Msgs),
			provider.Message{
				ID:        "m3",
				Role:      provider.RoleUser,
				TurnIndex: 2,
				Time:      time.Now(),
				Content:   []provider.Content{provider.TextBlock{Text: "now audit edge cases with a forked subagent"}},
			},
			provider.Message{
				ID:        "m4",
				Role:      provider.RoleAssistant,
				TurnIndex: 2,
				Time:      time.Now(),
				Content: []provider.Content{
					provider.ToolCallBlock{
						ID:        "tc_invoke_1",
						Name:      "invoke_subagent",
						Arguments: json.RawMessage(`{"role":"Edge Auditor","prompt":"audit","fork":true}`),
					},
				},
			},
		),
	}
	if err := st.writeMetaV2(parentID, recordMeta(parentRec)); err != nil {
		t.Fatalf("writeMetaV2 parent: %v", err)
	}

	childRec := &SessionRecord{
		ID:              childID,
		CWD:             dir,
		Title:           "Edge Auditor",
		Model:           parentRec.Model,
		Status:          "idle",
		CreatedAt:       now,
		UpdatedAt:       now,
		SessionKind:     SessionKindSubagent,
		ParentSessionID: parentID,
		RootSessionID:   parentID,
	}

	if err := cloneConversationHistoryForFork(st, parentRec, childRec, "Forked subagent spawned here"); err != nil {
		t.Fatalf("cloneConversationHistoryForFork failed: %v", err)
	}
	if err := st.writeMetaV2(childID, recordMeta(childRec)); err != nil {
		t.Fatalf("writeMetaV2 child: %v", err)
	}

	if childRec.TotalMsgs != 5 {
		t.Fatalf("child TotalMsgs = %d, want 5 (4 parent msgs + 1 synthetic close tool_result)", childRec.TotalMsgs)
	}

	// Read back full cloned transcript from v2 store and verify wire validity.
	entries, err := st.v2.ReadTurnIndex(childID)
	if err != nil || len(entries) == 0 {
		t.Fatalf("ReadTurnIndex child: entries=%v err=%v", entries, err)
	}
	clonedMsgs, _, err := st.v2.ReadTurnRange(childID, entries[0].TurnSeq, entries[len(entries)-1].TurnSeq)
	if err != nil {
		t.Fatalf("ReadTurnRange child: %v", err)
	}
	if len(clonedMsgs) != 5 {
		t.Fatalf("clonedMsgs len = %d, want 5", len(clonedMsgs))
	}
	last := clonedMsgs[len(clonedMsgs)-1]
	if last.Role != provider.RoleTool {
		t.Fatalf("expected trailing synthetic RoleTool closing unmatched tool_use, got %s", last.Role)
	}
	tr, ok := last.Content[0].(provider.ToolResultBlock)
	if !ok || tr.CallID != "tc_invoke_1" {
		t.Fatalf("expected synthetic ToolResultBlock for tc_invoke_1, got %+v", last.Content)
	}
	tb := tr.Content[0].(provider.TextBlock)
	if !strings.Contains(tb.Text, "Forked subagent spawned here") {
		t.Fatalf("unexpected synthetic close text: %q", tb.Text)
	}
}

func TestInvokeSubagentToolSchemaAndForkValidation(t *testing.T) {
	t.Parallel()
	tool := &tools.InvokeSubagentTool{Host: &stubSubagentHost{}, SessionID: "sess_p"}
	if !strings.Contains(string(tool.Schema()), `"fork"`) {
		t.Fatalf("expected invoke_subagent schema to expose fork property")
	}
	// fork + sessionId continuation must return a clear error.
	_, err := tool.Execute(context.Background(), json.RawMessage(`{"sessionId":"sess_c","prompt":"hi","fork":true}`), nil)
	if err == nil || !strings.Contains(err.Error(), "fork cannot be combined") {
		t.Fatalf("expected fork+sessionId error, got %v", err)
	}
	// fork: true on a new spawn passes Fork=true and reports forked="true".
	host := &stubSubagentHost{}
	tool.Host = host
	res, err := tool.Execute(context.Background(), json.RawMessage(`{"role":"Auditor","prompt":"check","fork":true}`), nil)
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if !host.lastReq.Fork {
		t.Fatal("expected SubagentSpawnRequest.Fork == true")
	}
	foundForkAttr := false
	for _, attr := range res.Attrs {
		if attr.Key == "forked" && attr.Value == "true" {
			foundForkAttr = true
		}
	}
	if !foundForkAttr {
		t.Fatalf("expected forked=true attr on ToolResult, got %+v", res.Attrs)
	}
}

type stubSubagentHost struct {
	lastReq tools.SubagentSpawnRequest
}

func (h *stubSubagentHost) InvokeSubagent(_ context.Context, callerID string, req tools.SubagentSpawnRequest) (tools.SubagentHandle, error) {
	h.lastReq = req
	return tools.SubagentHandle{
		SessionID:     "sess_sa_1",
		ParentID:      callerID,
		Role:          req.Role,
		Agent:         "general",
		Model:         "m",
		WorkspaceMode: "inherit",
		WorkspacePath: "/tmp",
		Status:        "running",
		Depth:         1,
		Forked:        req.Fork,
	}, nil
}

func (*stubSubagentHost) SendSubagentMessage(context.Context, string, string, string) (tools.SubagentHandle, error) {
	return tools.SubagentHandle{}, nil
}
func (*stubSubagentHost) AwaitSubagents(context.Context, string, []string, string, time.Duration, func()) (tools.SubagentAwaitResult, error) {
	return tools.SubagentAwaitResult{}, nil
}
func (*stubSubagentHost) ManageSubagents(context.Context, string, string, []string) ([]tools.SubagentStatusSnapshot, string, error) {
	return nil, "", nil
}
func (*stubSubagentHost) ReadSubagentTranscript(context.Context, string, []string, int, int) ([]tools.SubagentStatusSnapshot, string, error) {
	return nil, "", nil
}
