package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/runner"
	"indirect/indirect-code-daemon/packages/skills"
)

func TestPlanModeRunCodePTCWorksAndRejectsShellWrites(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "spec.txt"), []byte("architecture plan spec\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	builtins, errs := builtinSkills()
	if len(errs) > 0 {
		t.Fatalf("builtin skills errors: %v", errs)
	}
	prevReg := swapSkillRegistry(&skillStore{list: builtins})
	t.Cleanup(func() { swapSkillRegistry(prevReg) })
	planSkills := map[string]skills.SessionSkill{
		"plan": {Priority: 1, Active: true},
	}
	eff, err := skills.Resolve(builtins, planSkills, "agentic")
	if err != nil {
		t.Fatalf("resolve plan skills: %v", err)
	}
	if got := eff.ToolDecision("run_code"); got != skills.PolicyYolo {
		t.Fatalf("plan mode run_code policy = %q, want %q", got, skills.PolicyYolo)
	}

	readTool := &tools.ReadTool{CWD: ws}
	globTool := &tools.GlobTool{CWD: ws}
	runCodeTool := &tools.ExecScriptTool{
		CWD:          ws,
		ReadOnlyMode: true,
		PTC: &tools.PTCOptions{
			Read: readTool,
			Glob: globTool,
		},
	}

	snap := workerSnapshot{
		options: SessionOptions{Mode: "agentic", Access: "ask"},
		skills:  planSkills,
	}
	if !isPlanModeSnapshot(snap) {
		t.Fatal("expected isPlanModeSnapshot(plan) == true")
	}
	tb := &turnBridge{
		ctx:        context.Background(),
		reg:        core.NewRegistry(readTool, globTool, runCodeTool, &tools.WriteTool{CWD: ws}, &tools.EditTool{CWD: ws}),
		snap:       snap,
		skillEff:   eff,
		sessionCWD: ws,
	}
	if !tb.isExecScriptReadOnly() {
		t.Fatal("expected turnBridge.isExecScriptReadOnly() == true in plan mode")
	}
	effReg := tb.effectiveRegistry()
	if _, ok := effReg["run_code"]; !ok {
		t.Fatalf("plan mode effectiveRegistry must expose run_code, got %v", registryNames(effReg))
	}
	if _, ok := effReg["write"]; ok {
		t.Fatal("plan mode effectiveRegistry must NOT expose write")
	}
	if _, ok := effReg["edit"]; ok {
		t.Fatal("plan mode effectiveRegistry must NOT expose edit")
	}

	// Auto-approved PTC execution in plan mode via sessionActor.onWorkerApprovalReq (even with Access="ask").
	ptcArgs := json.RawMessage(`{"code":"return tools.read({ path: 'spec.txt' }).trim();","readonly":true}`)
	st := newDiskStore(t.TempDir())
	planRec := &SessionRecord{
		ID:      "sess_plan_ptc",
		CWD:     ws,
		Options: SessionOptions{Mode: "agentic", Access: "ask"},
		Skills:  planSkills,
	}
	planActor := newSessionActor(planRec.ID, planRec, st, nil, nil, nil)
	planActor.state = stateRunning
	planActor.gen = 1
	planReply := make(chan approvalOutcome, 1)
	planActor.onWorkerApprovalReq(workerApprovalReqMsg{
		gen:   1,
		id:    "tc_plan_1",
		tool:  "run_code",
		args:  ptcArgs,
		reply: planReply,
	})
	if out := <-planReply; !out.approved {
		t.Fatalf("plan mode read-only run_code must auto-approve without human prompt, got %+v", out)
	}
	res, err := runCodeTool.Execute(context.Background(), ptcArgs, nil)
	if err != nil || res.IsError {
		t.Fatalf("plan mode run_code PTC failed: err=%v res=%+v", err, res)
	}
	if !strings.Contains(resultText(res), "architecture plan spec") {
		t.Fatalf("unexpected plan mode PTC output: %q", resultText(res))
	}

	// OS/shell mutation attempts are strictly rejected in plan mode.
	badArgs := json.RawMessage(`{"code":"await $\x60echo pwned > escape.txt\x60"}`)
	badRes, err := runCodeTool.Execute(context.Background(), badArgs, nil)
	if err == nil && !badRes.IsError {
		t.Fatalf("expected plan mode run_code to reject shell call, got ok: %q", resultText(badRes))
	}
	if _, statErr := os.Stat(filepath.Join(ws, "escape.txt")); !os.IsNotExist(statErr) {
		t.Fatal("plan mode run_code must not create escape.txt")
	}
}

func TestLegacyExecScriptAliasAcrossCoreSkillsAndRules(t *testing.T) {
	ws := t.TempDir()

	// 1. Model tool-call alias: legacy "exec_script" routes cleanly to "run_code" in RepairToolCall, Registry, and Agent loop.
	runCodeTool := &tools.ExecScriptTool{
		CWD:          ws,
		ReadOnlyMode: true,
		PTC:          &tools.PTCOptions{},
	}
	reg := core.NewRegistry(runCodeTool)
	if got, err := reg.Get("exec_script"); err != nil || got.Name() != "run_code" {
		t.Fatalf("Registry.Get(exec_script) = (%v, %v), want run_code", got, err)
	}
	rep, err := core.RepairToolCall("exec_script", json.RawMessage(`{"code":"return 40 + 2;","readonly":true}`), reg)
	if err != nil || rep.Name != "run_code" {
		t.Fatalf("RepairToolCall(exec_script) = (%+v, %v), want Name=run_code", rep, err)
	}

	var observedResult string
	callIdx := 0
	mockClient := &phase3StubClient{
		streamFn: func(_ context.Context, req provider.Request) ([]provider.Event, error) {
			callIdx++
			if callIdx == 1 {
				return []provider.Event{
					provider.EventStart{Model: req.Model, Provider: "anthropic"},
					provider.EventDone{
						Stop: provider.StopToolUse,
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Content: []provider.Content{
								provider.ToolCallBlock{
									ID:        "tc_legacy_1",
									Name:      "exec_script",
									Arguments: json.RawMessage(`{"code":"return 40 + 2;","readonly":true}`),
								},
							},
						},
					},
				}, nil
			}
			for _, m := range req.Messages {
				for _, blk := range m.Content {
					if tr, ok := blk.(provider.ToolResultBlock); ok && tr.CallID == "tc_legacy_1" {
						for _, inner := range tr.Content {
							if tb, ok := inner.(provider.TextBlock); ok {
								observedResult += tb.Text
							}
						}
					}
				}
			}
			return []provider.Event{
				provider.EventStart{Model: req.Model, Provider: "anthropic"},
				provider.EventTextDelta{Delta: "done"},
				provider.EventDone{
					Stop: provider.StopEnd,
					Message: provider.Message{
						Role:    provider.RoleAssistant,
						Content: []provider.Content{provider.TextBlock{Text: "done"}},
					},
				},
			}, nil
		},
	}
	ag := core.NewAgent(mockClient, "test-model", "system", reg)
	if err := ag.Prompt(context.Background(), "run legacy exec_script", nil, nil); err != nil {
		t.Fatalf("Agent.Prompt with legacy exec_script failed: %v", err)
	}
	if !strings.Contains(observedResult, "42") {
		t.Fatalf("expected legacy exec_script tool call to execute run_code and return 42, got %q", observedResult)
	}

	// 2. User custom .js skill alias: standalone AND spreading builtin agentic_base.
	builtinsSources := builtinSkillSources()
	userSkills, loadErrs := skills.LoadSet([]skills.Source{
		{
			Path: "legacy_standalone.js",
			Data: []byte(`export default { name: "legacy_standalone", description: "Legacy standalone", mode: "agentic", usable: "yolo", permissions: { exec_script: "yolo" }, body: "hi" };`),
		},
		{
			Path: "legacy_override_yolo.js",
			Data: []byte(`import base from "skill:agentic_base"; export default { ...base, name: "legacy_override_yolo", description: "Override base", usable: "deny", base: true, permissions: { ...base.permissions, exec_script: "yolo" } };`),
		},
		{
			Path: "legacy_override_deny.js",
			Data: []byte(`import base from "skill:agentic_base"; export default { ...base, name: "legacy_override_deny", description: "Deny base", usable: "deny", base: true, permissions: { ...base.permissions, exec_script: "deny" } };`),
		},
	}, builtinsSources)
	if len(loadErrs) > 0 {
		t.Fatalf("legacy user skills failed to load: %v", loadErrs)
	}
	if got := userSkills["legacy_standalone"].Permissions["run_code"].Policy; got != skills.PolicyYolo {
		t.Fatalf("legacy_standalone run_code policy = %q, want yolo", got)
	}
	if got := userSkills["legacy_override_yolo"].Permissions["run_code"].Policy; got != skills.PolicyYolo {
		t.Fatalf("legacy_override_yolo (spreading agentic_base) run_code policy = %q, want yolo", got)
	}
	if got := userSkills["legacy_override_deny"].Permissions["run_code"].Policy; got != skills.PolicyDeny {
		t.Fatalf("legacy_override_deny (spreading agentic_base) run_code policy = %q, want deny", got)
	}

	// 3. Saved permission rules & session grants naming "exec_script" govern "run_code" via sessionActor.onWorkerApprovalReq.
	builtins, bErrs := builtinSkills()
	if len(bErrs) > 0 {
		t.Fatalf("builtin skills errors: %v", bErrs)
	}
	prevReg := swapSkillRegistry(&skillStore{list: builtins})
	t.Cleanup(func() { swapSkillRegistry(prevReg) })
	shellArgs := json.RawMessage(`{"code":"import fs from 'node:fs'; console.log(fs.existsSync('.'));"}`)
	st := newDiskStore(t.TempDir())

	allowRec := &SessionRecord{
		ID:      "sess_legacy_allow",
		CWD:     ws,
		Options: SessionOptions{Mode: "agentic", Access: "ask"},
		Skills:  map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}},
		SessionGrants: []tools.PermissionRule{
			{ID: "g1", Kind: "tool", Pattern: "exec_script", Effect: "allow"},
		},
	}
	allowActor := newSessionActor(allowRec.ID, allowRec, st, nil, nil, nil)
	allowActor.state = stateRunning
	allowActor.gen = 1
	allowRep := make(chan approvalOutcome, 1)
	allowActor.onWorkerApprovalReq(workerApprovalReqMsg{gen: 1, id: "tc_allow", tool: "run_code", args: shellArgs, reply: allowRep})
	if out := <-allowRep; !out.approved {
		t.Fatalf("legacy session grant for exec_script must allow run_code, got %+v", out)
	}

	denyRec := &SessionRecord{
		ID:      "sess_legacy_deny",
		CWD:     ws,
		Options: SessionOptions{Mode: "agentic", Access: "auto"},
		Skills:  map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}},
		SessionGrants: []tools.PermissionRule{
			{ID: "g2", Kind: "tool", Pattern: "exec_script", Effect: "deny"},
		},
	}
	denyActor := newSessionActor(denyRec.ID, denyRec, st, nil, nil, nil)
	denyActor.state = stateRunning
	denyActor.gen = 1
	denyRep := make(chan approvalOutcome, 1)
	denyActor.onWorkerApprovalReq(workerApprovalReqMsg{gen: 1, id: "tc_deny", tool: "run_code", args: shellArgs, reply: denyRep})
	if out := <-denyRep; out.approved {
		t.Fatalf("legacy session deny grant for exec_script must block run_code, got %+v", out)
	}

	// 4. Historical WAL/runner/compaction/bg_dedupe paths accept both "run_code" and legacy "exec_script".
	failed := core.ExtractFailedCommands([]provider.Message{
		{
			Role: provider.RoleAssistant,
			Content: []provider.Content{
				provider.ToolCallBlock{ID: "c1", Name: "exec_script", Arguments: json.RawMessage(`{"code":"throw new Error('old')"}`)},
				provider.ToolCallBlock{ID: "c2", Name: "run_code", Arguments: json.RawMessage(`{"code":"throw new Error('new')"}`)},
			},
		},
		{
			Role: provider.RoleTool,
			Content: []provider.Content{
				provider.ToolResultBlock{CallID: "c1", Content: []provider.Content{provider.TextBlock{Text: "Error: old"}}, IsError: true},
				provider.ToolResultBlock{CallID: "c2", Content: []provider.Content{provider.TextBlock{Text: "Error: new"}}, IsError: true},
			},
		},
	})
	if len(failed) != 2 {
		t.Fatalf("ExtractFailedCommands must recognize both exec_script and run_code, got %+v", failed)
	}
	if bgFingerprint("exec_script", "console.log(1)") != bgFingerprint("run_code", "console.log(1)") {
		t.Fatal("bgFingerprint must normalize exec_script and run_code identically")
	}
	legacySpec := runner.Spec{
		JobID:     "job_legacy_1",
		SessionID: "sess_1",
		Kind:      "exec_script",
		Code:      "console.log('ok')",
		CWD:       ws,
		Root:      ws,
		OutPath:   filepath.Join(ws, "out.log"),
		BrainPath: filepath.Join(ws, "brain.log"),
	}
	if err := legacySpec.Validate(); err != nil {
		t.Fatalf("runner.Spec.Validate() must accept legacy Kind=exec_script: %v", err)
	}
}

type phase3StubClient struct {
	streamFn func(ctx context.Context, req provider.Request) ([]provider.Event, error)
}

func (c *phase3StubClient) Name() string { return "anthropic" }

func (c *phase3StubClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	evs, err := c.streamFn(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan provider.Event, len(evs))
	for _, ev := range evs {
		ch <- ev
	}
	close(ch)
	return ch, nil
}
