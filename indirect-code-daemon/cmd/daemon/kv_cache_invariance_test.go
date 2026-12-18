package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

func marshalWire(t *testing.T, req provider.Request) ([]byte, map[string]json.RawMessage) {
	t.Helper()
	client := provider.NewGatewayAnthropic("k", "http://gw/anthropic/v1", provider.Model{
		ID:            req.Model,
		ContextWindow: 200000,
		MaxOutput:     8192,
	})
	_, raw, err := provider.BuildWireRequest(client, req)
	if err != nil {
		t.Fatalf("BuildWireRequest: %v", err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal wire: %v", err)
	}
	return raw, obj
}

func TestKVCacheLeak1SkillPrefixAnchoredAcrossTurnsAndDeltaOnChange(t *testing.T) {
	t.Parallel()
	mark := func() map[string]string {
		m := map[string]string{}
		markTurnPrompt(m)
		return m
	}

	effBuild := skills.Effective{
		Mode:   "agentic",
		Order:  []string{"build"},
		Bodies: map[string]string{"build": "BUILD INSTRUCTIONS"},
	}
	effBuildReview := skills.Effective{
		Mode:   "agentic",
		Order:  []string{"build", "review"},
		Bodies: map[string]string{"build": "BUILD INSTRUCTIONS", "review": "REVIEW CHECKLIST"},
	}

	// 1. Legacy injectSkillsPrefix itself anchors on Turn 1 and NEVER removes
	//    <skill> from Turn k-1 when Turn k opens.
	turn1Msgs := []provider.Message{
		{ID: "u1", Role: provider.RoleUser, Meta: mark(), Content: []provider.Content{provider.TextBlock{Text: "first request"}}},
	}
	turn2Msgs := []provider.Message{
		turn1Msgs[0],
		{ID: "a1", Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "first reply"}}},
		{ID: "u2", Role: provider.RoleUser, Meta: mark(), Content: []provider.Content{provider.TextBlock{Text: "second request"}}},
	}
	turn3Msgs := append(append([]provider.Message(nil), turn2Msgs...),
		provider.Message{ID: "a2", Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "second reply"}}},
		provider.Message{ID: "u3", Role: provider.RoleUser, Meta: mark(), Content: []provider.Content{provider.TextBlock{Text: "third request"}}},
	)

	prefix := buildSkillPrefix(effBuild)
	inj1 := injectSkillsPrefix(turn1Msgs, prefix)
	inj2 := injectSkillsPrefix(turn2Msgs, prefix)
	inj3 := injectSkillsPrefix(turn3Msgs, prefix)

	b1, _ := json.Marshal(inj1[0].Content)
	b2, _ := json.Marshal(inj2[0].Content)
	b3, _ := json.Marshal(inj3[0].Content)
	if !bytes.Equal(b1, b2) || !bytes.Equal(b1, b3) {
		t.Fatalf("Turn 1 message mutated across turns (KV cache bust!):\nt1=%s\nt2=%s\nt3=%s", b1, b2, b3)
	}
	if len(inj2[2].Content) != 1 || len(inj3[4].Content) != 1 {
		t.Fatalf("later turns must NOT re-inject full <skill> block when Turn 1 anchors the epoch")
	}

	// 2. SkillEpochState: anchors once on Turn 1, stays silent on Turn 2, emits
	//    an append-only <skill-update> delta on Turn 3 ONLY when skills change,
	//    and stays silent again on Turn 4 while keeping Turn 1..3 byte-identical!
	var epoch SkillEpochState
	e1 := InjectSkillsEpoch(&epoch, turn1Msgs, effBuild)
	e2 := InjectSkillsEpoch(&epoch, turn2Msgs, effBuild)
	e3 := InjectSkillsEpoch(&epoch, turn3Msgs, effBuildReview)
	turn4Msgs := append(append([]provider.Message(nil), turn3Msgs...),
		provider.Message{ID: "a3", Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "third reply"}}},
		provider.Message{ID: "u4", Role: provider.RoleUser, Meta: mark(), Content: []provider.Content{provider.TextBlock{Text: "fourth request"}}},
	)
	e4 := InjectSkillsEpoch(&epoch, turn4Msgs, effBuildReview)

	// Verify wire-level message prefix byte equality across Turn 1 -> 2 -> 3 -> 4!
	_, w1 := marshalWire(t, provider.Request{Model: "claude-sonnet-4-6", System: "sys", Messages: e1})
	_, w2 := marshalWire(t, provider.Request{Model: "claude-sonnet-4-6", System: "sys", Messages: e2})
	_, w3 := marshalWire(t, provider.Request{Model: "claude-sonnet-4-6", System: "sys", Messages: e3})
	_, w4 := marshalWire(t, provider.Request{Model: "claude-sonnet-4-6", System: "sys", Messages: e4})

	var wm1, wm2, wm3, wm4 []json.RawMessage
	_ = json.Unmarshal(w1["messages"], &wm1)
	_ = json.Unmarshal(w2["messages"], &wm2)
	_ = json.Unmarshal(w3["messages"], &wm3)
	_ = json.Unmarshal(w4["messages"], &wm4)

	// Note: Turn 1's message carries Breakpoint 4 cache_control when it is the
	// last user turn; compare block text/structure directly across epochs.
	t1U1, _ := json.Marshal(e1[0].Content)
	t2U1, _ := json.Marshal(e2[0].Content)
	t3U1, _ := json.Marshal(e3[0].Content)
	t4U1, _ := json.Marshal(e4[0].Content)
	if !bytes.Equal(t1U1, t2U1) || !bytes.Equal(t1U1, t3U1) || !bytes.Equal(t1U1, t4U1) {
		t.Fatalf("anchored Turn 1 mutated across skill changes:\nt1=%s\nt3=%s\nt4=%s", t1U1, t3U1, t4U1)
	}
	// Turn 2 (unchanged skills) gets zero skill injection.
	if len(e2[2].Content) != 1 {
		t.Fatalf("unchanged Turn 2 must not receive skill injection: %+v", e2[2].Content)
	}
	// Turn 3 (review added) gets ONLY the <skill-update> delta for review (never repeating build).
	if len(e3[4].Content) != 2 {
		t.Fatalf("changed Turn 3 must receive <skill-update> delta: %+v", e3[4].Content)
	}
	delta3 := e3[4].Content[0].(provider.TextBlock).Text
	if !strings.Contains(delta3, "<skill-update>") || !strings.Contains(delta3, "REVIEW CHECKLIST") || strings.Contains(delta3, "BUILD INSTRUCTIONS") {
		t.Fatalf("Turn 3 delta must contain only the new review skill, got:\n%s", delta3)
	}
	// Turn 4 (unchanged {build, review}) gets zero extra blocks AND preserves Turn 3's delta verbatim!
	t3U3, _ := json.Marshal(e3[4].Content)
	t4U3, _ := json.Marshal(e4[4].Content)
	if !bytes.Equal(t3U3, t4U3) {
		t.Fatalf("Turn 3 delta mutated on Turn 4:\nt3=%s\nt4=%s", t3U3, t4U3)
	}
	if len(e4[6].Content) != 1 {
		t.Fatalf("unchanged Turn 4 must not receive duplicate delta: %+v", e4[6].Content)
	}
	// Wire messages [0..4] (Turn 1..Turn 3 user) are byte-identical between Turn 3 (minus cache_control on last) and Turn 4!
	if !bytes.Equal(wm3[0], wm4[0]) || !bytes.Equal(wm3[1], wm4[1]) || !bytes.Equal(wm3[2], wm4[2]) || !bytes.Equal(wm3[3], wm4[3]) {
		t.Fatalf("wire prefix [0..3] drifted between Turn 3 and Turn 4")
	}

	// Turn 5: deactivate review -> compact deactivation delta on Turn 5, earlier turns untouched.
	turn5Msgs := append(append([]provider.Message(nil), turn4Msgs...),
		provider.Message{ID: "a4", Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "fourth reply"}}},
		provider.Message{ID: "u5", Role: provider.RoleUser, Meta: mark(), Content: []provider.Content{provider.TextBlock{Text: "fifth request"}}},
	)
	e5 := InjectSkillsEpoch(&epoch, turn5Msgs, effBuild)
	delta5 := e5[8].Content[0].(provider.TextBlock).Text
	if !strings.Contains(delta5, "<skill-update>") || !strings.Contains(delta5, "Deactivated skills") || !strings.Contains(delta5, "review") {
		t.Fatalf("Turn 5 deactivation delta wrong:\n%s", delta5)
	}

	// New compaction FoldBlock starts a fresh epoch and re-anchors full active skills after it.
	compactedMsgs := []provider.Message{
		{ID: "fb1", Role: provider.RoleUser, Meta: map[string]string{"compaction": "true", "block_id": "b1"}, Content: []provider.Content{provider.TextBlock{Text: "summary b1"}}},
		{ID: "u6", Role: provider.RoleUser, Meta: mark(), Content: []provider.Content{provider.TextBlock{Text: "post-compaction turn"}}},
	}
	e6 := InjectSkillsEpoch(&epoch, compactedMsgs, effBuild)
	if len(e6[0].Content) != 1 {
		t.Fatalf("FoldBlock must never be mutated: %+v", e6[0].Content)
	}
	if tb, ok := e6[1].Content[0].(provider.TextBlock); !ok || !strings.Contains(tb.Text, "BUILD INSTRUCTIONS") {
		t.Fatalf("first turn after compaction must re-anchor full active skills: %+v", e6[1].Content)
	}
}

func TestKVCacheLeak2StaticDynamicSystemSplitAndDelta(t *testing.T) {
	t.Parallel()
	wsA := t.TempDir()
	wsB := t.TempDir()

	// Static prefix must be 100% byte-identical across CWD, access mode, brainDir,
	// swarmScratchDir, and MCP changes (even across parent vs child worktrees).
	partsA, snapA := BuildSystemPromptParts(
		DaemonConfig{}, wsA, SessionOptions{Mode: "agentic", Access: "auto"},
		wsA+"/brainA", "", "", nil, "",
	)
	partsB, snapB := BuildSystemPromptParts(
		DaemonConfig{}, wsB, SessionOptions{Mode: "agentic", Access: "full"},
		wsB+"/brainB", wsB+"/swarm", "", nil, "\n<mcp_servers>srv1</mcp_servers>\n",
	)
	if partsA.Static != partsB.Static {
		t.Fatalf("SystemStatic drifted across runtime contexts:\nA=%q\nB=%q", partsA.Static, partsB.Static)
	}
	if strings.Contains(partsA.Static, wsA) || strings.Contains(partsA.Static, "Sandbox:") || strings.Contains(partsA.Static, "brainA") || strings.Contains(partsA.Static, "Session workspace") {
		t.Fatalf("SystemStatic leaked volatile runtime context:\n%s", partsA.Static)
	}
	if !strings.Contains(partsA.Dynamic, wsA) || !strings.Contains(partsA.Dynamic, "Sandbox:") {
		t.Fatalf("SystemDynamic missing CWD or Sandbox:\n%s", partsA.Dynamic)
	}
	if !strings.HasPrefix(partsA.Combined(), partsA.Static) || !strings.HasPrefix(partsB.Combined(), partsB.Static) {
		t.Fatal("Combined() must place immutable Static prefix strictly at byte 0")
	}

	// Unchanged dynamic snapshot emits empty delta.
	_, snapA2 := BuildSystemPromptParts(
		DaemonConfig{}, wsA, SessionOptions{Mode: "agentic", Access: "auto"},
		wsA+"/brainA", "", "", nil, "",
	)
	noDelta := ComputeSystemDelta(snapA, snapA2)
	if noDelta.Changed || noDelta.Text != "" {
		t.Fatalf("unchanged dynamic context must emit no delta: %+v", noDelta)
	}

	// Changing access mode + adding MCP + date produces a minimal delta naming only changed/removed keys.
	snapDated := WithSystemDynamicDate(snapB, "2026-12-18")
	delta := ComputeSystemDelta(snapA, snapDated)
	if !delta.Changed || !strings.Contains(delta.Text, "<system-reminder>") || !strings.Contains(delta.Text, "2026-12-18") || !strings.Contains(delta.Text, "srv1") {
		t.Fatalf("expected dynamic delta with date and MCP update, got: %+v", delta)
	}
	foundRemovedSandbox := false
	for _, k := range delta.RemovedKeys {
		if k == "sandbox" {
			foundRemovedSandbox = true
		}
	}
	if !foundRemovedSandbox {
		t.Fatalf("switching auto -> full must record sandbox in RemovedKeys, got %v", delta.RemovedKeys)
	}

	// Wire-level verification: system[0] stays byte-identical on Anthropic wire when SystemDynamic changes.
	_, wireA := marshalWire(t, provider.Request{
		Model:         "claude-sonnet-4-6",
		System:        partsA.Static,
		SystemDynamic: partsA.Dynamic,
		Messages:      []provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "hi"}}}},
	})
	_, wireB := marshalWire(t, provider.Request{
		Model:         "claude-sonnet-4-6",
		System:        partsB.Static,
		SystemDynamic: partsB.Dynamic,
		Messages:      []provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "hi"}}}},
	})
	var sysA, sysB []json.RawMessage
	_ = json.Unmarshal(wireA["system"], &sysA)
	_ = json.Unmarshal(wireB["system"], &sysB)
	if len(sysA) != 2 || len(sysB) != 2 || !bytes.Equal(sysA[0], sysB[0]) {
		t.Fatalf("system block 0 drifted across dynamic changes:\nA=%s\nB=%s", wireA["system"], wireB["system"])
	}
}

func TestKVCacheLeak3MonotonicSentToolCatalogPreservesToolsAcrossPlanBuildSwitch(t *testing.T) {

	master := registryForTest()
	buildEff := skills.Effective{
		Mode:       "agentic",
		HasVisible: true,
		Chain: []skills.Skill{{
			Name: "build",
			Permissions: map[string]skills.PermSpec{
				"read":  {Policy: skills.PolicyAsk},
				"write": {Policy: skills.PolicyAsk},
				"edit":  {Policy: skills.PolicyAsk},
				"bash":  {Policy: skills.PolicyAsk},
			},
		}},
	}
	planEff := skills.Effective{
		Mode:       "agentic",
		HasVisible: true,
		Chain: []skills.Skill{{
			Name: "plan",
			Permissions: map[string]skills.PermSpec{
				"read":  {Policy: skills.PolicyAsk},
				"write": {Policy: skills.PolicyDeny},
				"edit":  {Policy: skills.PolicyDeny},
				"bash":  {Policy: skills.PolicyAsk},
			},
		}},
	}

	// 1. SentToolCatalog keeps req.Tools byte-identical across Build -> Plan -> Build,
	//    while fail-closing write/edit execution during Plan mode.
	cat := NewSentToolCatalog(true)
	regBuild1 := cat.Merge(skillsRegistry(master, buildEff), nil)
	regPlan := cat.Merge(skillsRegistry(master, planEff), nil)
	regBuild2 := cat.Merge(skillsRegistry(master, buildEff), nil)

	_, wireBuild1 := marshalWire(t, provider.Request{
		Model:    "claude-sonnet-4-6",
		Tools:    regBuild1.Specs(),
		Messages: []provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "hi"}}}},
	})
	_, wirePlan := marshalWire(t, provider.Request{
		Model:    "claude-sonnet-4-6",
		Tools:    regPlan.Specs(),
		Messages: []provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "hi"}}}},
	})
	_, wireBuild2 := marshalWire(t, provider.Request{
		Model:    "claude-sonnet-4-6",
		Tools:    regBuild2.Specs(),
		Messages: []provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "hi"}}}},
	})
	if !bytes.Equal(wireBuild1["tools"], wirePlan["tools"]) || !bytes.Equal(wireBuild1["tools"], wireBuild2["tools"]) {
		t.Fatalf("req.Tools drifted across Build -> Plan -> Build switch:\nbuild1=%s\nplan=%s\nbuild2=%s",
			wireBuild1["tools"], wirePlan["tools"], wireBuild2["tools"])
	}
	if ToolDefinitionsFingerprint(regBuild1.Specs()) != ToolDefinitionsFingerprint(regPlan.Specs()) {
		t.Fatal("ToolDefinitionsFingerprint must stay identical across Build -> Plan")
	}

	// Direct execution of retained-but-disabled write tool in Plan mode fails closed.
	writeInPlan, err := regPlan.Get("write")
	if err != nil {
		t.Fatalf("expected retained write tool declaration in Plan mode: %v", err)
	}
	res, err := writeInPlan.Execute(context.Background(), json.RawMessage(`{"path":"x","content":"y"}`), nil)
	if err != nil || !res.IsError {
		t.Fatalf("disabled write tool in Plan mode must fail closed with IsError=true: res=%+v err=%v", res, err)
	}

	// Hard-denied security boundaries ALWAYS strip even previously-advertised tools.
	regMonitor := cat.Merge(skillsRegistry(master, planEff), func(name string) bool {
		return name == "write" || name == "edit"
	})
	if _, ok := regMonitor["write"]; ok {
		t.Fatal("hardDenied tool must be stripped even from SentToolCatalog")
	}

	// 2. turnBridge.effectiveRegistry() itself is monotonic mid-turn: Build -> Plan
	//    on the same turnBridge never shrinks advertised tools.
	prevReg := skillRegistry()
	defer swapSkillRegistry(prevReg)
	swapSkillRegistry(&skillStore{list: map[string]skills.Skill{
		"build": buildEff.Chain[0],
		"plan":  planEff.Chain[0],
	}})
	w := &turnBridge{
		reg:      master,
		skillEff: buildEff,
		snap:     workerSnapshot{options: SessionOptions{Mode: "agentic"}},
	}
	midBuild := w.effectiveRegistry()
	w.skillEff = planEff
	midPlan := w.effectiveRegistry()
	if _, ok := midBuild["write"]; !ok {
		t.Fatal("midBuild missing write")
	}
	if _, ok := midPlan["write"]; !ok {
		t.Fatal("midPlan shrunk write out of req.Tools (KV cache bust!)")
	}
	if _, ok := midPlan["edit"]; !ok {
		t.Fatal("midPlan shrunk edit out of req.Tools (KV cache bust!)")
	}
	if ToolDefinitionsFingerprint(midBuild.Specs()) != ToolDefinitionsFingerprint(midPlan.Specs()) {
		t.Fatalf("mid-turn Build -> Plan changed req.Tools bytes:\nbuild=%v\nplan=%v", midBuild.Specs(), midPlan.Specs())
	}

	// 3. ConstantModeToolCatalog keeps Plan and Build wire tools identical from Turn 1.
	constPlan := ConstantModeToolCatalog(master, skillsRegistry(master, planEff), "agentic", nil)
	constBuild := ConstantModeToolCatalog(master, skillsRegistry(master, buildEff), "agentic", nil)
	if ToolDefinitionsFingerprint(constPlan.Specs()) != ToolDefinitionsFingerprint(constBuild.Specs()) {
		t.Fatal("ConstantModeToolCatalog must emit identical tool specs in Plan and Build from Turn 1")
	}
	// Verify talk-exclusive ceiling is still respected by ConstantModeToolCatalog.
	constTalk := ConstantModeToolCatalog(master, nil, "talk", nil)
	if _, ok := constTalk["bash"]; ok {
		t.Fatal("ConstantModeToolCatalog must never expose agentic-exclusive bash in talk mode")
	}
}
