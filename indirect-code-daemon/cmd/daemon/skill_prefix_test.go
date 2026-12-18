package main

import (
	"strings"
	"testing"

	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

func TestBuildSkillPrefixOrdersAndWraps(t *testing.T) {
	t.Parallel()
	eff := skills.Effective{
		Order:  []string{"plan", "review"},
		Bodies: map[string]string{"plan": "plan body", "review": "review body"},
	}
	got := buildSkillPrefix(eff)
	want := "<skill id=\"plan\">plan body</skill>\n<skill id=\"review\">review body</skill>"
	if got != want {
		t.Fatalf("prefix:\n%q\nwant:\n%q", got, want)
	}
	if buildSkillPrefix(skills.Effective{}) != "" {
		t.Fatal("empty skill set must produce no prefix")
	}
}

func TestInjectSkillsPrefixIsRequestOnly(t *testing.T) {
	t.Parallel()
	meta := map[string]string{}
	markTurnPrompt(meta)
	msgs := []provider.Message{
		{ID: "m1", Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "old turn"}}},
		{ID: "m2", Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "reply"}}},
		{ID: "m3", Role: provider.RoleUser, Meta: meta, Content: []provider.Content{provider.TextBlock{Text: "current"}}},
	}
	out := injectSkillsPrefix(msgs, "<skill id=\"x\">body</skill>")

	// The marked message gains the prefix as its first block...
	blocks := out[2].Content
	if len(blocks) != 2 {
		t.Fatalf("expected 2 blocks, got %d", len(blocks))
	}
	if tb, ok := blocks[0].(provider.TextBlock); !ok || tb.Text != "<skill id=\"x\">body</skill>" {
		t.Fatalf("first block must be the prefix, got %v", blocks[0])
	}
	// ...while the ORIGINAL list is untouched (request-only injection).
	if len(msgs[2].Content) != 1 {
		t.Fatal("transcript copy must not carry the skill prefix")
	}
	// Other messages are untouched.
	if out[0].ID != "m1" || len(out[0].Content) != 1 {
		t.Fatal("non-marked messages must stay as they are")
	}
	// No prefix, no transformation.
	same := injectSkillsPrefix(msgs, "")
	if len(same) != 3 || len(same[2].Content) != 1 {
		t.Fatal("empty prefix must be a no-op")
	}
	// Unmarked history: injection is skipped entirely.
	unmarked := []provider.Message{{ID: "u", Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "hi"}}}}
	if got := injectSkillsPrefix(unmarked, "<skill/>"); len(got[0].Content) != 1 {
		t.Fatal("must not inject without a marked message")
	}
}

func TestSkillsDescriptionListsAvailableSkills(t *testing.T) {

	prev := skillRegistry()
	defer func() { swapSkillRegistry(prev) }()
	swapSkillRegistry(&skillStore{list: map[string]skills.Skill{
		"plan":   {Name: "plan", Description: "planning", Mode: "agentic", Usable: "ask"},
		"secret": {Name: "secret", Description: "hidden", Mode: "agentic", Usable: "deny"},
		"talky":  {Name: "talky", Description: "chat", Mode: "talk"},
	}})
	sec := skillRegistry().skillsDescription("agentic", map[string]skills.SessionSkill{
		"plan": {Active: true},
	})
	if !strings.Contains(sec, "- plan: planning") {
		t.Fatalf("available skill must be listed:\n%s", sec)
	}
	if strings.Contains(sec, "secret") {
		t.Fatalf("usable:deny skill must stay hidden:\n%s", sec)
	}
	if strings.Contains(sec, "talky") {
		t.Fatalf("other-mode skill must not be listed:\n%s", sec)
	}
}

func TestInjectSkillsPrefixSurvivesSplitTurnCompaction(t *testing.T) {
	t.Parallel()
	prefix := "<skill id=\"build\">build skill instructions</skill>"

	// Simulate mid-turn split-turn compaction: the turn's opening skill_prefix="1"
	// user message was folded into FoldBlock b2, leaving only FoldBlocks + assistant/tool tail
	// (no non-compaction RoleUser message in the kept tail at all).
	folded := []provider.Message{
		{
			ID:      "fb1",
			Role:    provider.RoleUser,
			Meta:    map[string]string{"compaction": "true", "block_id": "b1"},
			Content: []provider.Content{provider.TextBlock{Text: "<system-reminder>## Context Summary (compacted)\n[FoldBlock b1]</system-reminder>"}},
		},
		{
			ID:      "fb2",
			Role:    provider.RoleUser,
			Meta:    map[string]string{"compaction": "true", "block_id": "b2", "compaction_last_block": "true"},
			Content: []provider.Content{provider.TextBlock{Text: "<system-reminder>## Context Summary (compacted)\n[FoldBlock b2]</system-reminder>"}},
		},
		{
			ID:   "a8",
			Role: provider.RoleAssistant,
			Content: []provider.Content{
				provider.ToolCallBlock{ID: "tc8", Name: "read", Arguments: []byte(`{"path":"main.go"}`)},
			},
		},
		{
			ID:   "t8",
			Role: provider.RoleTool,
			Content: []provider.Content{
				provider.ToolResultBlock{CallID: "tc8", Content: []provider.Content{provider.TextBlock{Text: "package main"}}},
			},
		},
	}

	out := injectSkillsPrefix(folded, prefix)
	if len(out) != len(folded)+1 {
		t.Fatalf("expected anchored fallback message inserted after FoldBlocks: got len=%d want %d", len(out), len(folded)+1)
	}
	// FoldBlocks b1 and b2 must remain completely untouched so Breakpoint 3 KV cache stays byte-identical.
	if out[0].ID != "fb1" || len(out[0].Content) != 1 || out[1].ID != "fb2" || len(out[1].Content) != 1 {
		t.Fatalf("FoldBlocks must not be mutated by fallback skill injection: %+v", out[:2])
	}
	// Active <skill> block must be anchored right after b2 at index 2, before assistant/tool tail.
	if out[2].Role != provider.RoleUser || len(out[2].Content) != 1 {
		t.Fatalf("expected RoleUser anchor at idx 2, got %+v", out[2])
	}
	if tb, ok := out[2].Content[0].(provider.TextBlock); !ok || tb.Text != prefix {
		t.Fatalf("expected skill prefix at idx 2, got %+v", out[2].Content[0])
	}
	if out[3].ID != "a8" || out[4].ID != "t8" {
		t.Fatalf("expected kept tail preserved after anchor, got %+v", out[3:])
	}
	// Caller's slice must remain untouched.
	if len(folded) != 4 || folded[2].ID != "a8" {
		t.Fatalf("original projected slice was mutated")
	}

	// Verify the anchored output builds a valid Anthropic wire payload with cache_control still on b2
	// and the active skill body delivered on the wire.
	client := provider.NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", provider.Model{ID: "m", ContextWindow: 128000, MaxOutput: 8192})
	_, rawBody, err := provider.BuildWireRequest(client, provider.Request{
		Model:     "m",
		MaxTokens: 1024,
		Messages:  out,
	})
	if err != nil {
		t.Fatalf("BuildWireRequest failed on fallback-injected split-turn messages: %v", err)
	}
	wireStr := string(rawBody)
	if !strings.Contains(wireStr, "build skill instructions") {
		t.Fatalf("expected active skill body on wire after split-turn compaction, got: %s", wireStr)
	}
	// b2's text must appear BEFORE the skill block (preserving b2's cache_control boundary).
	if idxB2, idxSkill := strings.Index(wireStr, "[FoldBlock b2]"), strings.Index(wireStr, "build skill instructions"); idxB2 < 0 || idxSkill < idxB2 {
		t.Fatalf("expected FoldBlock b2 before anchored skill block on wire (b2=%d, skill=%d)", idxB2, idxSkill)
	}

	// When a steering RoleUser arrives later in the same split turn, the skill anchor stays
	// at index 2 (position-stable for prompt cache) instead of jumping to the steering message.
	withSteer := append(append([]provider.Message(nil), folded...), provider.Message{
		ID:      "steer1",
		Role:    provider.RoleUser,
		Content: []provider.Content{provider.TextBlock{Text: "also check tests"}},
	})
	outSteer := injectSkillsPrefix(withSteer, prefix)
	if len(outSteer) != len(withSteer)+1 {
		t.Fatalf("expected stable anchor with steering message: len=%d", len(outSteer))
	}
	if tb, ok := outSteer[2].Content[0].(provider.TextBlock); !ok || tb.Text != prefix {
		t.Fatalf("expected skill prefix to remain anchored at idx 2 with steering message, got %+v", outSteer[2])
	}

	// When a new turn opens with a marked skill_prefix="1" message AFTER FoldBlocks,
	// primary path wins and injects ONLY onto the marked message (never duplicating after b2).
	markedMeta := map[string]string{}
	markTurnPrompt(markedMeta)
	newTurn := append(append([]provider.Message(nil), folded...), provider.Message{
		ID:      "u_new",
		Role:    provider.RoleUser,
		Meta:    markedMeta,
		Content: []provider.Content{provider.TextBlock{Text: "next turn"}},
	})
	outNew := injectSkillsPrefix(newTurn, prefix)
	if len(outNew) != len(newTurn) {
		t.Fatalf("expected primary marked injection without extra fallback message: len=%d want %d", len(outNew), len(newTurn))
	}
	if tb, ok := outNew[len(outNew)-1].Content[0].(provider.TextBlock); !ok || tb.Text != prefix {
		t.Fatalf("expected skill prefix on new marked turn prompt, got %+v", outNew[len(outNew)-1].Content)
	}
}
