package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/skills"
)

func waitWSEvent(t *testing.T, h *wsHarness, typ string, match func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		for i := len(h.sent) - 1; i >= 0; i-- {
			m := h.sent[i]
			if m["type"] == typ && (match == nil || match(m)) {
				h.mu.Unlock()
				return m
			}
		}
		h.mu.Unlock()
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for WS event %q", typ)
	return nil
}

func TestGuardPolicyConfigValidationAndWSRoundTrip(t *testing.T) {
	t.Parallel()
	for _, valid := range []string{"", "ask", "allow", "deny", "ALLOW", " Deny "} {
		cfg := &DaemonConfig{Settings: HarnessSettings{
			SensitiveDaemonReadPolicy:    valid,
			ShellPipeToInterpreterPolicy: valid,
		}}
		if err := validateEditableConfig(cfg); err != nil {
			t.Fatalf("expected guard policy %q to validate, got %v", valid, err)
		}
	}
	if err := validateEditableConfig(&DaemonConfig{Settings: HarnessSettings{SensitiveDaemonReadPolicy: "yolo"}}); err == nil {
		t.Fatal("expected invalid sensitive_daemon_read_policy to fail validation")
	}
	if err := validateEditableConfig(&DaemonConfig{Settings: HarnessSettings{ShellPipeToInterpreterPolicy: "never"}}); err == nil {
		t.Fatal("expected invalid shell_pipe_to_interpreter_policy to fail validation")
	}

	h := newWSHarness(t)
	h.send(map[string]any{"type": "pull", "id": float64(1), "collection": "config"})
	pullEv := waitWSEvent(t, h, "pull-response", nil)
	rawBytes, _ := json.Marshal(pullEv)
	var pulled struct {
		Items []struct {
			Revision string          `json:"revision"`
			Settings HarnessSettings `json:"settings"`
		} `json:"items"`
	}
	_ = json.Unmarshal(rawBytes, &pulled)
	if len(pulled.Items) != 1 {
		t.Fatalf("expected 1 config pull item, got %+v", pulled)
	}
	if pulled.Items[0].Settings.SensitiveDaemonReadPolicy != "ask" ||
		pulled.Items[0].Settings.ShellPipeToInterpreterPolicy != "ask" {
		t.Fatalf("expected default guard policies=ask, got %+v", pulled.Items[0].Settings)
	}

	h.send(map[string]any{
		"type":             "update_config",
		"requestId":        "req-guard-1",
		"expectedRevision": pulled.Items[0].Revision,
		"settings": map[string]any{
			"sensitive_daemon_read_policy":     "deny",
			"shell_pipe_to_interpreter_policy": "allow",
		},
	})
	upd := waitWSEvent(t, h, "config_updated", func(m map[string]any) bool { return m["requestId"] == "req-guard-1" })
	if upd["success"] != true {
		t.Fatalf("update_config failed: %+v", upd)
	}

	// Reject invalid values on update_config cleanly (must NOT silently default to ask).
	h.send(map[string]any{
		"type":      "update_config",
		"requestId": "req-guard-bad",
		"settings": map[string]any{
			"sensitive_daemon_read_policy": "invalid_val",
		},
	})
	badUpd := waitWSEvent(t, h, "config_updated", func(m map[string]any) bool { return m["requestId"] == "req-guard-bad" })
	if badUpd["success"] != false {
		t.Fatalf("expected invalid guard policy to be rejected, got %+v", badUpd)
	}

	loaded := h.cfg.load()
	if loaded.Settings.SensitiveDaemonReadPolicy != "deny" || loaded.Settings.ShellPipeToInterpreterPolicy != "allow" {
		t.Fatalf("persisted guard policies mismatch: %+v", loaded.Settings)
	}
}

func TestConfigPolicyChangeReEvaluatesPausedGuardApproval(t *testing.T) {
	t.Parallel()
	useBuiltinSkillRegistry(t)
	h := newWSHarness(t)

	wsDir := t.TempDir()
	daemonDir := filepath.Join(t.TempDir(), ".indirect-code")
	if err := os.MkdirAll(daemonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sensFile := filepath.Join(daemonDir, "projects.json")
	if err := os.WriteFile(sensFile, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}

	outCh := make(chan approvalOutcome, 2)
	release := make(chan struct{})
	defer close(release)
	h.sup.testStartWorker = func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		rawArgs, _ := json.Marshal(map[string]any{"path": sensFile})
		ch := make(chan approvalOutcome, 1)
		env.inbox <- Envelope{
			Payload: workerApprovalReqMsg{
				gen:    snap.gen,
				id:     "ap-sens-1",
				callID: "ap-sens-1",
				tool:   "read",
				args:   rawArgs,
				reply:  ch,
			},
			Epoch: snap.epoch,
		}
		select {
		case out := <-ch:
			outCh <- out
		case <-ctx.Done():
		}
		<-release
		env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen}, Epoch: snap.epoch}
	}

	rec := &SessionRecord{
		ID:        "s_guard_live",
		CWD:       wsDir,
		Title:     "Guard Live",
		Model:     "m",
		Status:    "idle",
		Jailed:    false,
		Options:   SessionOptions{Mode: "agentic", Access: "full"},
		Skills:    map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}},
		CreatedAt: 1,
		UpdatedAt: 1,
	}
	if err := newDiskStore(h.dir).saveSessionSync(rec); err != nil {
		t.Fatal(err)
	}

	h.send(map[string]any{
		"type":      "prompt",
		"sessionId": "s_guard_live",
		"text":      "read daemon file",
		"options":   map[string]any{"mode": "agentic", "access": "full"},
	})
	apprEv := waitWSEvent(t, h, "tool_approval_request", func(m map[string]any) bool { return m["callId"] == "ap-sens-1" })
	if apprEv["callId"] != "ap-sens-1" || apprEv["guardKind"] != tools.GuardKindSensitiveDaemonRead {
		t.Fatalf("unexpected approval request (want guardKind=%q): %+v", tools.GuardKindSensitiveDaemonRead, apprEv)
	}

	// Switching sensitive_daemon_read_policy to "allow" in Host Settings while
	// the session is in Full mode must immediately auto-approve the paused request!
	h.send(map[string]any{
		"type":      "update_config",
		"requestId": "req-allow-sens",
		"settings": map[string]any{
			"sensitive_daemon_read_policy": "allow",
		},
	})
	upd := waitWSEvent(t, h, "config_updated", func(m map[string]any) bool { return m["requestId"] == "req-allow-sens" })
	if upd["success"] != true {
		t.Fatalf("update_config failed: %+v", upd)
	}

	select {
	case out := <-outCh:
		if !out.approved || out.stale || out.sensitiveDaemonReadPolicy != "allow" {
			t.Fatalf("expected live auto-approval after guard policy=allow, got %+v", out)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("paused sensitive daemon read approval did not auto-resolve when host setting changed to allow")
	}
}

func TestParentAccessPropagatesToSubagentsGrandchildrenAndAutoApproves(t *testing.T) {
	t.Parallel()
	wsDir := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	release := make(chan struct{})
	defer close(release)

	workerFn := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		<-release
		env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen}, Epoch: snap.epoch}
	}

	h := newSubagentTestHarness(t, wsDir, workerFn)

	// Create parent in "auto" mode.
	parentRec := h.createParentSession("parent_acc", "auto", nil)

	// Spawn child and grandchild subagents (inherit "auto" from parent).
	childH, err := h.subagents.InvokeSubagent(context.Background(), parentRec.ID, tools.SubagentSpawnRequest{
		Role:   "Child Worker",
		Agent:  "general",
		Prompt: "read outside file",
	})
	if err != nil {
		t.Fatalf("spawn child failed: %v", err)
	}
	childID := childH.SessionID
	grandchildH, err := h.subagents.InvokeSubagent(context.Background(), childID, tools.SubagentSpawnRequest{
		Role:   "Grandchild Worker",
		Agent:  "general",
		Prompt: "wait for access sync",
	})
	if err != nil {
		t.Fatalf("spawn grandchild failed: %v", err)
	}
	grandchildID := grandchildH.SessionID

	waitState := func(id, want string) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			res := h.sup.route(id, true)
			if res.Error == "" {
				rc := make(chan any, 1)
				res.Control <- watchdogPingMsg{Reply: rc}
				if rep := (<-rc).(watchdogReport); rep.State == want {
					return
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("session %s never reached state %q", id, want)
	}
	waitState(childID, stateRunning)

	// Put child into awaitingApproval for outside-workspace read.
	childRes := h.sup.route(childID, false)
	if childRes.Error != "" {
		t.Fatalf("route child failed: %s", childRes.Error)
	}
	rawArgs, _ := json.Marshal(map[string]any{"path": outsideFile})
	directReply := make(chan approvalOutcome, 1)
	childRes.Inbox <- Envelope{
		SessionID: childID,
		Payload: workerApprovalReqMsg{
			gen:    1,
			id:     "ap-child-outside",
			callID: "ap-child-outside",
			tool:   "read",
			args:   rawArgs,
			reply:  directReply,
		},
	}
	waitState(childID, stateAwaitAppr)

	// Now switch PARENT to "full" via jailMsg!
	parentRes := h.sup.route(parentRec.ID, false)
	if parentRes.Error != "" {
		t.Fatalf("route parent failed: %s", parentRes.Error)
	}
	parentRes.Inbox <- Envelope{
		SessionID: parentRec.ID,
		Payload:   jailMsg{Access: "full", Jail: false},
	}

	// 1. Child's paused approval MUST auto-approve immediately!
	select {
	case out := <-directReply:
		if !out.approved || out.stale || out.accessMode != "full" {
			t.Fatalf("expected child paused approval to auto-approve in full mode, got %+v", out)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("child paused approval did not auto-approve when parent switched to full")
	}
	waitState(childID, stateRunning)

	// 2. Both child AND grandchild must now have Access="full" and Jailed=false!
	for _, cid := range []string{childID, grandchildID} {
		deadline := time.Now().Add(4 * time.Second)
		synced := false
		for time.Now().Before(deadline) {
			r := h.sup.route(cid, true)
			if r.Error == "" {
				rr := make(chan any, 1)
				r.Inbox <- Envelope{Payload: readReqMsg{What: "session", Reply: rr}}
				if rec, ok := (<-rr).(readResult).Payload.(*SessionRecord); ok {
					if rec.Options.Access == "full" && !rec.Jailed {
						synced = true
						break
					}
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !synced {
			t.Fatalf("descendant %s did not sync to access=full after parent changed", cid)
		}
	}

	// 3. Switching parent back to "ask" must also cascade back to child AND grandchild!
	parentRes.Inbox <- Envelope{
		SessionID: parentRec.ID,
		Payload:   jailMsg{Access: "ask", Jail: true},
	}
	for _, cid := range []string{childID, grandchildID} {
		deadline := time.Now().Add(4 * time.Second)
		synced := false
		for time.Now().Before(deadline) {
			r := h.sup.route(cid, true)
			if r.Error == "" {
				rr := make(chan any, 1)
				r.Inbox <- Envelope{Payload: readReqMsg{What: "session", Reply: rr}}
				if rec, ok := (<-rr).(readResult).Payload.(*SessionRecord); ok {
					if rec.Options.Access == "ask" && rec.Jailed {
						synced = true
						break
					}
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !synced {
			t.Fatalf("descendant %s did not sync back to access=ask after parent changed", cid)
		}
	}
}

func TestParentFullSwitchPropagatesToSwarmWorkerAndPreservesSecretAndGuardPrompts(t *testing.T) {
	t.Parallel()
	wsDir := t.TempDir()
	release := make(chan struct{})
	defer close(release)

	workerFn := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		<-release
		env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen}, Epoch: snap.epoch}
	}
	h := newSwarmTestHarness(t, wsDir, workerFn)

	// Coordinator starts in "auto".
	coordRec := h.createCoordinator("coord_acc")

	addOut, err := h.swarms.SwarmAction(context.Background(), coordRec.ID, 1, tools.SwarmToolRequest{
		Action: "add",
		Name:   "worker-a",
		Brief:  "do task",
	})
	if err != nil {
		t.Fatalf("swarm Add failed: %v", err)
	}
	workerID, _ := addOut.Details["conversation_id"].(string)
	if workerID == "" {
		t.Fatalf("expected conversation_id in swarm Add details, got %+v", addOut.Details)
	}

	// Wait until worker is running.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		r := h.sup.route(workerID, true)
		if r.Error == "" {
			rc := make(chan any, 1)
			r.Control <- watchdogPingMsg{Reply: rc}
			if (<-rc).(watchdogReport).State == stateRunning {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Put worker into awaitingApproval on a normal mid-exec outside read (should auto-approve when coord switches to full).
	workerRes := h.sup.route(workerID, false)
	midExecReply := make(chan approvalOutcome, 1)
	workerRes.Inbox <- Envelope{
		SessionID: workerID,
		Payload: workerApprovalReqMsg{
			gen:     1,
			id:      "ap-swarm-mid",
			callID:  "ap-swarm-mid",
			tool:    "bash",
			midExec: true,
			meta: &tools.ToolApprovalMeta{
				Capability: "fs_read",
				Target:     "/etc/hosts",
				Reason:     "Read file outside workspace",
				Risk:       "medium",
				AccessMode: "auto",
			},
			reply: midExecReply,
		},
	}
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		rc := make(chan any, 1)
		workerRes.Control <- watchdogPingMsg{Reply: rc}
		if (<-rc).(watchdogReport).State == stateAwaitAppr {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Coordinator switches to "full"!
	coordRes := h.sup.route(coordRec.ID, false)
	coordRes.Inbox <- Envelope{
		SessionID: coordRec.ID,
		Payload:   jailMsg{Access: "full", Jail: false},
	}

	// Swarm worker midExec approval auto-approves immediately and worker switches to Access="full"!
	select {
	case out := <-midExecReply:
		if !out.approved || out.stale || out.accessMode != "full" {
			t.Fatalf("expected swarm worker midExec auto-approval in full mode, got %+v", out)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("swarm worker midExec approval did not auto-approve when coordinator switched to full")
	}

	// Now verify ask-mode secret prompt stays paused even in full mode!
	secretReply := make(chan approvalOutcome, 1)
	workerRes.Inbox <- Envelope{
		SessionID: workerID,
		Payload: workerApprovalReqMsg{
			gen:          1,
			id:           "ap-secret-stay",
			callID:       "ap-secret-stay",
			tool:         "bash",
			secretPrompt: true,
			meta: &tools.ToolApprovalMeta{
				Capability: "secret",
				Target:     "$[SECRET:API_KEY]$",
				Reason:     "Ask-mode secret",
				Risk:       "high",
				AccessMode: "full",
			},
			reply: secretReply,
		},
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rc := make(chan any, 1)
		workerRes.Control <- watchdogPingMsg{Reply: rc}
		if (<-rc).(watchdogReport).State == stateAwaitAppr {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	// Re-send parentAccessSyncMsg{Access:"full"} — MUST NOT auto-approve ask-mode secret!
	workerRes.Inbox <- Envelope{
		SessionID: workerID,
		Payload:   parentAccessSyncMsg{Access: "full", Jailed: false, SourceID: coordRec.ID},
	}
	select {
	case out := <-secretReply:
		t.Fatalf("ask-mode secret prompt must NEVER auto-approve on full access sync, got %+v", out)
	case <-time.After(150 * time.Millisecond):
	}

	// Timeout on ask-mode secret MUST auto-deny WITHOUT cancelling the turn!
	workerRes.Inbox <- Envelope{
		SessionID: workerID,
		Payload:   stateTimeoutMsg{ID: "ap-secret-stay"},
	}
	select {
	case out := <-secretReply:
		if out.stale || out.approved || out.decision != "deny" || !strings.Contains(out.reason, "timed out") {
			t.Fatalf("expected auto-deny with timeout reason for secret approval, got %+v", out)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("secret approval timeout did not wake waiter with auto-deny")
	}
	// Worker must still be in stateRunning (turn NOT canceled)!
	rc := make(chan any, 1)
	workerRes.Control <- watchdogPingMsg{Reply: rc}
	if rep := (<-rc).(watchdogReport); rep.State != stateRunning {
		t.Fatalf("expected worker to stay stateRunning after secret approval timeout, got %s", rep.State)
	}

	// Also verify midExec with GuardKindSensitiveDaemonRead stays paused in full mode when policy="ask"!
	guardReply := make(chan approvalOutcome, 1)
	workerRes.Inbox <- Envelope{
		SessionID: workerID,
		Payload: workerApprovalReqMsg{
			gen:     1,
			id:      "ap-guard-mid",
			callID:  "ap-guard-mid",
			tool:    "bash",
			midExec: true,
			meta: &tools.ToolApprovalMeta{
				Capability: "fs_read",
				Target:     "/home/user/.indirect-code/projects.json",
				Reason:     "Reading protected daemon path requires confirmation",
				Risk:       "high",
				AccessMode: "full",
				GuardKind:  tools.GuardKindSensitiveDaemonRead,
			},
			reply: guardReply,
		},
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rc := make(chan any, 1)
		workerRes.Control <- watchdogPingMsg{Reply: rc}
		if (<-rc).(watchdogReport).State == stateAwaitAppr {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	select {
	case out := <-guardReply:
		t.Fatalf("midExec sensitive_daemon_read guard (policy=ask) must NOT auto-approve in full mode, got %+v", out)
	case <-time.After(150 * time.Millisecond):
	}
	// Resolve timeout so cleanup finishes cleanly.
	workerRes.Inbox <- Envelope{
		SessionID: workerID,
		Payload:   stateTimeoutMsg{ID: "ap-guard-mid"},
	}
	out := <-guardReply
	if out.stale || out.approved || out.decision != "deny" {
		t.Fatalf("expected guard midExec timeout to auto-deny, got %+v", out)
	}
}

func TestAuditRegressions_OverlayPreservationMidExecEnvRuleAlwaysAllowAndSeq(t *testing.T) {
	t.Parallel()
	useBuiltinSkillRegistry(t)
	h := newWSHarness(t)

	wsDir := t.TempDir()
	envFile := filepath.Join(wsDir, ".env")
	if err := os.WriteFile(envFile, []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	daemonDir := filepath.Join(t.TempDir(), ".indirect-code")
	if err := os.MkdirAll(daemonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sensFile := filepath.Join(daemonDir, "projects.json")
	if err := os.WriteFile(sensFile, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Add broad workspace allow rule (<ws>/**) to config — MUST NOT bypass protected .env in midExec!
	cfg := *h.cfg.load()
	cfg.Settings.PermissionRules = []tools.PermissionRule{
		{ID: "r_ws_all", Effect: "allow", Kind: "fs_read", Pattern: filepath.ToSlash(wsDir) + "/**"},
	}
	h.cfg.store(&cfg)

	release := make(chan struct{})
	defer close(release)
	h.sup.testStartWorker = func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		<-release
		env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen}, Epoch: snap.epoch}
	}

	makeRec := func(id, access string, kind string, parent string) *SessionRecord {
		return &SessionRecord{
			ID:              id,
			CWD:             wsDir,
			Title:           id,
			Model:           "m",
			Status:          "idle",
			Jailed:          access != "full",
			Options:         SessionOptions{Mode: "agentic", Access: access},
			Skills:          map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}},
			SessionKind:     kind,
			ParentSessionID: parent,
			RootSessionID:   parent,
			AgentName:       "AuditChild",
			CreatedAt:       1,
			UpdatedAt:       1,
		}
	}
	st := newDiskStore(h.dir)
	for _, r := range []*SessionRecord{
		makeRec("s_audit_a", "ask", "", ""),
		makeRec("s_audit_b", "auto", "", ""),
		makeRec("s_audit_child", "auto", SessionKindSubagent, "s_audit_a"),
	} {
		if err := st.saveSessionSync(r); err != nil {
			t.Fatal(err)
		}
	}

	startTurn := func(sid, access string) {
		h.send(map[string]any{
			"type":      "prompt",
			"sessionId": sid,
			"text":      "go",
			"options":   map[string]any{"mode": "agentic", "access": access},
		})
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			r := h.sup.route(sid, true)
			if r.Error == "" {
				rc := make(chan any, 1)
				r.Control <- watchdogPingMsg{Reply: rc}
				if (<-rc).(watchdogReport).State == stateRunning {
					return
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("session %s did not reach stateRunning", sid)
	}
	startTurn("s_audit_a", "ask")
	startTurn("s_audit_b", "auto")
	startTurn("s_audit_child", "auto")

	// 1. Mid-exec fs_read on protected .env MUST still prompt in auto mode despite broad <ws>/** rule!
	resB := h.sup.route("s_audit_b", false)
	envReply := make(chan approvalOutcome, 1)
	resB.Inbox <- Envelope{
		SessionID: "s_audit_b",
		Payload: workerApprovalReqMsg{
			gen:     1,
			id:      "ap-env-mid",
			callID:  "ap-env-mid",
			tool:    "bash",
			midExec: true,
			meta: &tools.ToolApprovalMeta{
				Capability: "fs_read",
				Target:     envFile,
				Reason:     "Protected .env",
				Risk:       "high",
				AccessMode: "auto",
			},
			reply: envReply,
		},
	}
	waitWSEvent(t, h, "tool_approval_request", func(m map[string]any) bool { return m["callId"] == "ap-env-mid" })
	select {
	case out := <-envReply:
		t.Fatalf("broad workspace allow rule must NOT auto-approve mid-exec .env read, got %+v", out)
	case <-time.After(100 * time.Millisecond):
	}
	// Resolve ap-env-mid via timeout so s_audit_b returns to running cleanly.
	resB.Inbox <- Envelope{SessionID: "s_audit_b", Payload: stateTimeoutMsg{ID: "ap-env-mid"}}
	<-envReply

	// 2. Live jailMsg (ask -> auto) while a sensitive_daemon_read approval is still paused
	//    MUST preserve pendingApproval in the emitted session_data with updated accessMode="auto" & guardKind!
	resA := h.sup.route("s_audit_a", false)
	sensArgs, _ := json.Marshal(map[string]any{"path": sensFile})
	sensReply := make(chan approvalOutcome, 1)
	resA.Inbox <- Envelope{
		SessionID: "s_audit_a",
		Payload: workerApprovalReqMsg{
			gen:    1,
			id:     "ap-overlay-keep",
			callID: "ap-overlay-keep",
			tool:   "read",
			args:   sensArgs,
			reply:  sensReply,
		},
	}
	waitWSEvent(t, h, "tool_approval_request", func(m map[string]any) bool { return m["callId"] == "ap-overlay-keep" })
	resA.Inbox <- Envelope{SessionID: "s_audit_a", Payload: jailMsg{Access: "auto", Jail: true}}
	sdEv := waitWSEvent(t, h, "session_data", func(m map[string]any) bool {
		b, err := json.Marshal(m)
		if err != nil {
			return false
		}
		var wire struct {
			Session struct {
				ID      string `json:"id"`
				Options struct {
					Access string `json:"access"`
				} `json:"options"`
			} `json:"session"`
		}
		if err := json.Unmarshal(b, &wire); err != nil {
			return false
		}
		return wire.Session.ID == "s_audit_a" && wire.Session.Options.Access == "auto"
	})
	wireBytes, _ := json.Marshal(sdEv)
	var sdWire struct {
		Session struct {
			PendingApproval *struct {
				CallID     string `json:"callId"`
				AccessMode string `json:"accessMode"`
				GuardKind  string `json:"guardKind"`
			} `json:"pendingApproval"`
		} `json:"session"`
	}
	if err := json.Unmarshal(wireBytes, &sdWire); err != nil {
		t.Fatalf("unmarshal session_data: %v", err)
	}
	pa := sdWire.Session.PendingApproval
	if pa == nil || pa.CallID != "ap-overlay-keep" || pa.AccessMode != "auto" || pa.GuardKind != tools.GuardKindSensitiveDaemonRead {
		t.Fatalf("session_data on live access switch must preserve pendingApproval with updated accessMode & guardKind, got %+v", pa)
	}
	resA.Inbox <- Envelope{SessionID: "s_audit_a", Payload: stateTimeoutMsg{ID: "ap-overlay-keep"}}
	<-sensReply

	// 3. "Always allow" on Session A MUST wake and auto-approve Session B paused on a matching tool call!
	outsideArgs, _ := json.Marshal(map[string]any{"path": outsideFile})
	outReplyA := make(chan approvalOutcome, 1)
	outReplyB := make(chan approvalOutcome, 1)
	resA.Inbox <- Envelope{SessionID: "s_audit_a", Payload: workerApprovalReqMsg{gen: 1, id: "ap-always-a", callID: "ap-always-a", tool: "read", args: outsideArgs, reply: outReplyA}}
	resB.Inbox <- Envelope{SessionID: "s_audit_b", Payload: workerApprovalReqMsg{gen: 1, id: "ap-always-b", callID: "ap-always-b", tool: "read", args: outsideArgs, reply: outReplyB}}
	waitWSEvent(t, h, "tool_approval_request", func(m map[string]any) bool { return m["callId"] == "ap-always-a" })
	waitWSEvent(t, h, "tool_approval_request", func(m map[string]any) bool { return m["callId"] == "ap-always-b" })
	resA.Inbox <- Envelope{SessionID: "s_audit_a", Payload: approvalResponseMsg{ID: "ap-always-a", Approved: true, Always: true, Decision: "always"}}
	if outA := <-outReplyA; !outA.approved {
		t.Fatalf("expected Session A approval to succeed, got %+v", outA)
	}
	select {
	case outB := <-outReplyB:
		if !outB.approved || outB.stale {
			t.Fatalf("expected Session B to auto-approve after Always allow on Session A, got %+v", outB)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("Session B did not wake/auto-approve after Always allow updated host config from Session A")
	}

	// 4. Out-of-order parentAccessSyncMsg (lower Seq) MUST NOT revert newer access state!
	resC := h.sup.route("s_audit_child", false)
	resC.Inbox <- Envelope{SessionID: "s_audit_child", Payload: parentAccessSyncMsg{Access: "full", Jailed: false, SourceID: "s_audit_a", Seq: 100}}
	resC.Inbox <- Envelope{SessionID: "s_audit_child", Payload: parentAccessSyncMsg{Access: "ask", Jailed: true, SourceID: "s_audit_a", Seq: 50}}
	rr := make(chan any, 1)
	resC.Inbox <- Envelope{SessionID: "s_audit_child", Payload: readReqMsg{What: "session", Reply: rr}}
	childRec := (<-rr).(readResult).Payload.(*SessionRecord)
	if childRec.Options.Access != "full" || childRec.Jailed {
		t.Fatalf("stale lower-Seq parentAccessSyncMsg reverted child access: access=%q jailed=%v", childRec.Options.Access, childRec.Jailed)
	}

	// 5. Child approval timeout system_notice forwards provenance to parent without leaking internal flag!
	childApprReply := make(chan approvalOutcome, 1)
	resC.Inbox <- Envelope{
		SessionID: "s_audit_child",
		Payload: workerApprovalReqMsg{
			gen:          1,
			id:           "ap-child-to",
			callID:       "ap-child-to",
			tool:         "bash",
			secretPrompt: true,
			meta:         &tools.ToolApprovalMeta{Capability: "secret", Target: "$[SECRET:X]$", Risk: "high", AccessMode: "full"},
			reply:        childApprReply,
		},
	}
	waitWSEvent(t, h, "tool_approval_request", func(m map[string]any) bool { return m["callId"] == "ap-child-to" })
	resC.Inbox <- Envelope{SessionID: "s_audit_child", Payload: stateTimeoutMsg{ID: "ap-child-to"}}
	<-childApprReply
	snEv := waitWSEvent(t, h, "system_notice", func(m map[string]any) bool { return m["sessionId"] == "s_audit_child" })
	if snEv["parentSessionId"] != "s_audit_a" || snEv["rootSessionId"] != "s_audit_a" || snEv["agentName"] != "AuditChild" {
		t.Fatalf("child timeout system_notice missing provenance: %+v", snEv)
	}
	if _, leaked := snEv["forwardToParent"]; leaked {
		t.Fatalf("internal forwardToParent flag must not leak onto wire: %+v", snEv)
	}

	// 6. VerdictAsk -> VerdictAsk host guard tightening (allow -> ask) in auto mode refreshes
	//    pendingApproval metadata (guardKind, canAllowSession/Always=false) and emits session_data!
	cfgAllow := *h.cfg.load()
	cfgAllow.Settings.SensitiveDaemonReadPolicy = "allow"
	cfgAllow.Settings.ShellPipeToInterpreterPolicy = "ask"
	h.cfg.store(&cfgAllow)

	reEvalReply := make(chan approvalOutcome, 1)
	resA.Inbox <- Envelope{
		SessionID: "s_audit_a",
		Payload: workerApprovalReqMsg{
			gen:    1,
			id:     "ap-ask-to-ask",
			callID: "ap-ask-to-ask",
			tool:   "read",
			args:   sensArgs,
			reply:  reEvalReply,
		},
	}
	initialEv := waitWSEvent(t, h, "tool_approval_request", func(m map[string]any) bool { return m["callId"] == "ap-ask-to-ask" })
	if initialEv["guardKind"] != nil && initialEv["guardKind"] != "" {
		t.Fatalf("expected empty guardKind when sensitive_daemon_read_policy=allow, got %+v", initialEv)
	}
	// Tighten policy to "ask" -> must refresh pendingApproval with guardKind=sensitive_daemon_read & canAllowAlways=false!
	cfgAsk := *h.cfg.load()
	cfgAsk.Settings.SensitiveDaemonReadPolicy = "ask"
	h.cfg.store(&cfgAsk)
	h.sup.notifyResidentsConfigPolicyChanged()
	sdTight := waitWSEvent(t, h, "session_data", func(m map[string]any) bool {
		b, err := json.Marshal(m)
		if err != nil {
			return false
		}
		var wire struct {
			Session struct {
				ID              string `json:"id"`
				PendingApproval *struct {
					CallID         string `json:"callId"`
					GuardKind      string `json:"guardKind"`
					CanAllowAlways bool   `json:"canAllowAlways"`
				} `json:"pendingApproval"`
			} `json:"session"`
		}
		if err := json.Unmarshal(b, &wire); err != nil {
			return false
		}
		return wire.Session.ID == "s_audit_a" &&
			wire.Session.PendingApproval != nil &&
			wire.Session.PendingApproval.CallID == "ap-ask-to-ask" &&
			wire.Session.PendingApproval.GuardKind == tools.GuardKindSensitiveDaemonRead &&
			!wire.Session.PendingApproval.CanAllowAlways
	})
	if sdTight == nil {
		t.Fatal("expected updated session_data after guard policy tightening")
	}
	// Tighten further to "deny" without notifying (simulating dropped notify) -> late approval click MUST still deny!
	cfgDeny := *h.cfg.load()
	cfgDeny.Settings.SensitiveDaemonReadPolicy = "deny"
	h.cfg.store(&cfgDeny)
	resA.Inbox <- Envelope{SessionID: "s_audit_a", Payload: approvalResponseMsg{ID: "ap-ask-to-ask", Approved: true, Decision: "once"}}
	if outDeny := <-reEvalReply; outDeny.approved || outDeny.decision != "deny" {
		t.Fatalf("late approval click when sensitive_daemon_read_policy=deny must be denied, got %+v", outDeny)
	}

	// 7. Dual-guard midExec (SensitiveDaemonGuard + ShellPipeGuard) in full mode MUST NOT auto-approve
	//    when only shell_pipe_to_interpreter_policy is relaxed to "allow" while sensitive_daemon_read_policy is "ask"!
	cfgDual := *h.cfg.load()
	cfgDual.Settings.SensitiveDaemonReadPolicy = "ask"
	cfgDual.Settings.ShellPipeToInterpreterPolicy = "ask"
	h.cfg.store(&cfgDual)
	resA.Inbox <- Envelope{SessionID: "s_audit_a", Payload: jailMsg{Access: "full", Jail: false}}
	dualReply := make(chan approvalOutcome, 1)
	resA.Inbox <- Envelope{
		SessionID: "s_audit_a",
		Payload: workerApprovalReqMsg{
			gen:     1,
			id:      "ap-dual-guard",
			callID:  "ap-dual-guard",
			tool:    "bash",
			midExec: true,
			meta: &tools.ToolApprovalMeta{
				Capability:           "exec",
				Target:               "sh",
				Reason:               "Dual guard test",
				Risk:                 "high",
				AccessMode:           "full",
				GuardKind:            tools.GuardKindShellPipeToInterpreter,
				SensitiveDaemonGuard: true,
				ShellPipeGuard:       true,
			},
			reply: dualReply,
		},
	}
	waitWSEvent(t, h, "tool_approval_request", func(m map[string]any) bool { return m["callId"] == "ap-dual-guard" })
	cfgDualRelax := *h.cfg.load()
	cfgDualRelax.Settings.ShellPipeToInterpreterPolicy = "allow"
	h.cfg.store(&cfgDualRelax)
	h.sup.notifyResidentsConfigPolicyChanged()
	select {
	case out := <-dualReply:
		t.Fatalf("dual-guard midExec must NOT auto-approve when only pipe guard was relaxed, got %+v", out)
	case <-time.After(120 * time.Millisecond):
	}
	resA.Inbox <- Envelope{SessionID: "s_audit_a", Payload: stateTimeoutMsg{ID: "ap-dual-guard"}}
	<-dualReply
}
