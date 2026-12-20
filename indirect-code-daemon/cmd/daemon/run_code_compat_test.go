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
	"indirect/indirect-code-daemon/packages/skills"
)

func TestPlanModeRunCodePTCWorksAndRejectsShellWrites(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "spec.txt"), []byte("architecture plan spec\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	builtins := useBuiltinSkillRegistry(t)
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
