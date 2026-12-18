package main

import (
	"encoding/json"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

func TestInspectImagesDaemonRegistrationWatchdogAndSkillInheritance(t *testing.T) {
	t.Parallel()
	// 1. Builtin skills: build, plan, learning, swarm, swarm_worker expose inspect_images;
	//    talk and swarm_monitor do NOT.
	builtins, errs := builtinSkills()
	if len(errs) > 0 {
		t.Fatalf("builtinSkills parse errors: %v", errs)
	}
	fullReg := registryForTest()
	if _, ok := fullReg["inspect_images"]; !ok {
		t.Fatal("registryForTest missing inspect_images")
	}

	for _, skillName := range []string{"build", "plan", "learning", "swarm", "swarm_worker"} {
		eff, err := skills.ResolveWithOptions(
			builtins,
			map[string]skills.SessionSkill{skillName: {Priority: 1, Active: true}},
			"agentic",
			skills.ResolveOptions{AllowInternalNever: true},
		)
		if err != nil {
			t.Fatalf("resolve %s: %v", skillName, err)
		}
		reg := skillsRegistry(fullReg, eff)
		if _, ok := reg["inspect_images"]; !ok {
			t.Fatalf("%s must expose inspect_images in effective registry", skillName)
		}
	}

	talkEff, err := skills.Resolve(builtins, map[string]skills.SessionSkill{"talk": {Priority: 1, Active: true}}, "talk")
	if err != nil {
		t.Fatalf("resolve talk: %v", err)
	}
	if _, ok := skillsRegistry(fullReg, talkEff)["inspect_images"]; ok {
		t.Fatal("talk mode must NOT expose inspect_images")
	}

	if reason := hardDeniedToolReason("inspect_images", SessionKindSwarmWorker, swarmRoleMonitor, "swarm_monitor", 1, true, map[string]skills.SessionSkill{"swarm_monitor": {Active: true}}); reason == "" {
		t.Fatal("swarm_monitor must hard-deny inspect_images")
	}

	// 2. turnBridge.handleEvent extends watchdog wait to >= tuneWaitProvider on
	//    inspect_images start, non-empty progress, and empty "" heartbeats.
	inbox := make(chan Envelope, 32)
	done := make(chan struct{})
	defer close(done)

	w := &turnBridge{
		env: workerEnv{
			inbox:   inbox,
			done:    done,
			actorID: "sess-inspect",
		},
		snap: workerSnapshot{gen: 1, epoch: 1, turnIndex: 1},
	}

	before := time.Now()
	w.handleEvent(core.EvToolExecutionStart{
		ID:        "call_img_1",
		Name:      "inspect_images",
		Args:      json.RawMessage(`{"prompt":"compare frames","glob":"frames/*.png"}`),
		StartedAt: before.UnixMilli(),
	})
	w.handleEvent(core.EvToolProgress{ID: "call_img_1", Text: "Inspecting 24 images · batch 1/2"})
	w.handleEvent(core.EvToolProgress{ID: "call_img_1", Text: ""})

	var waitDeadlines []int64
	var progressTexts []string
drain:
	for {
		select {
		case env := <-inbox:
			switch p := env.Payload.(type) {
			case workerWaitMsg:
				if p.op == "tool" {
					waitDeadlines = append(waitDeadlines, p.until)
				}
			case workerEmitMsg:
				if m, ok := p.event.(map[string]any); ok {
					if ev, ok := m["event"].(map[string]any); ok && ev["type"] == "tool_progress" {
						if txt, ok := ev["text"].(string); ok {
							progressTexts = append(progressTexts, txt)
						}
					}
				}
			}
		default:
			break drain
		}
	}

	if len(waitDeadlines) < 3 {
		t.Fatalf("expected 3 tool wait extensions (start + progress + empty heartbeat), got %d", len(waitDeadlines))
	}
	minExpected := before.Add(tuneWaitProvider - 2*time.Second).UnixMilli()
	for i, dl := range waitDeadlines {
		if dl < minExpected {
			t.Fatalf("wait extension %d deadline %d < %d (tuneWaitProvider=%s)", i, dl, minExpected, tuneWaitProvider)
		}
	}
	if len(progressTexts) != 1 || progressTexts[0] != "Inspecting 24 images · batch 1/2" {
		t.Fatalf("expected exactly 1 forwarded non-empty tool_progress (suppressing empty heartbeat), got %v", progressTexts)
	}

	// 3. resolveInspectImagesProvider tracks live parent model via curModel() + newSubagentClient().
	stubClient := &noopStreamClient{}
	w.client = stubClient
	w.modelInfo = provider.Model{ID: "claude-sonnet-4-6", Reasoning: true, MaxOutput: 32000}
	w.modelToUse = "claude-sonnet-4-6"
	c, m, id := w.resolveInspectImagesProvider()
	if c == nil || id != "claude-sonnet-4-6" || !m.Reasoning {
		t.Fatalf("unexpected resolveInspectImagesProvider result: client=%v model=%+v id=%q", c, m, id)
	}

	// Verify DebugToolInfo lists inspect_images for agentic mode only.
	var foundDebug bool
	for _, info := range buildNativeToolsList(t.TempDir(), "agentic") {
		if info.Name == "inspect_images" {
			foundDebug = true
			if len(info.AllowedModes) != 1 || info.AllowedModes[0] != "agentic" {
				t.Fatalf("debug inspect_images AllowedModes = %v, want [agentic]", info.AllowedModes)
			}
		}
	}
	if !foundDebug {
		t.Fatal("buildNativeToolsList missing inspect_images")
	}

	_ = tools.MaxInspectImages
}
