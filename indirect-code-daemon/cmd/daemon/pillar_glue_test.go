package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/rules"
	"indirect/indirect-code-daemon/packages/skills"
)

type captureTitleClient struct {
	reqs []provider.Request
}

func (c *captureTitleClient) Name() string { return "anthropic" }

func (c *captureTitleClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
	c.reqs = append(c.reqs, req)
	ch := make(chan provider.Event, 2)
	ch <- provider.EventDone{
		Stop: provider.StopToolUse,
		Message: provider.Message{
			Role: provider.RoleAssistant,
			Content: []provider.Content{
				provider.ToolCallBlock{
					ID:        "tc_title_1",
					Name:      setSessionTitleToolName,
					Arguments: json.RawMessage(`{"title":"Fix Login Bug"}`),
				},
			},
		},
	}
	close(ch)
	return ch, nil
}

func TestAutoTitleSetsNoCache(t *testing.T) {
	t.Parallel()
	client := &captureTitleClient{}
	title := autoTitleForModel(context.Background(), "Please fix the login bug", client, provider.Model{ID: "claude-sonnet-4-6", MaxOutput: 4096}, "claude-sonnet-4-6", "sess_1")
	if title != "Fix Login Bug" {
		t.Fatalf("unexpected title: %q", title)
	}
	if len(client.reqs) != 1 || !client.reqs[0].NoCache {
		t.Fatalf("autoTitleForModel must set NoCache=true, got reqs=%+v", client.reqs)
	}
}

func TestTurnBridgePathRulesNestedAgentsAndFileTrackerGlue(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	globalRoot := t.TempDir()

	// Create a workspace path-scoped rule (.indirect/rules/frontend.md) and a nested AGENTS.md.
	if err := os.MkdirAll(filepath.Join(ws, ".indirect", "rules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".indirect", "rules", "frontend.md"), []byte("---\npaths:\n  - \"web/**/*.tsx\"\n---\nUse semantic tokens only.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "web", "ui"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "web", "AGENTS.md"), []byte("Nested web guidelines."), 0o644); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(ws, "web", "ui", "Card.tsx")
	if err := os.WriteFile(targetFile, []byte("export const Card = () => <div />;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	w := &turnBridge{
		sessionCWD: ws,
		env:        workerEnv{rootDir: globalRoot},
		snap: workerSnapshot{
			options: SessionOptions{Mode: "agentic", Access: "auto"},
		},
	}
	parts, _, ruleRes := w.buildSystemPromptPartsWithRules(DaemonConfig{}, w.snap.options, "", "")
	if strings.Contains(parts.Dynamic, "Use semantic tokens only.") {
		t.Fatal("path-scoped rule must not leak into always-on SystemDynamic")
	}
	w.pathRuleMatcher = rules.NewPathRuleMatcher(ruleRes.PathRules)

	ft := tools.NewFileTracker()
	nested := tools.NewNestedAgentsTracker(ws)
	sb := tools.NewSandbox(ws)
	sb.Lock()

	readTool := &tools.ReadTool{
		CWD:              ws,
		Sandbox:          sb,
		FileTracker:      ft,
		NestedAgents:     nested,
		PathRulesContext: w.matchPathRulesForAbsPath,
	}
	writeTool := &tools.WriteTool{
		CWD:         ws,
		Sandbox:     sb,
		FileTracker: ft,
	}
	editTool := &tools.EditTool{
		CWD:              ws,
		Sandbox:          sb,
		FileTracker:      ft,
		PathRulesContext: w.matchPathRulesForAbsPath,
	}

	// 1. Unread existing file cannot be overwritten blindly by WriteTool.
	if _, err := writeTool.Execute(context.Background(), json.RawMessage(`{"path":"web/ui/Card.tsx","content":"clobber"}`), nil); err == nil {
		t.Fatal("expected unread-overwrite guard to refuse blind write")
	}

	// 2. Reading web/ui/Card.tsx injects nested AGENTS.md + path-scoped rule (tagged untrusted) ONCE.
	res1, err := readTool.Execute(context.Background(), json.RawMessage(`{"path":"web/ui/Card.tsx"}`), nil)
	if err != nil {
		t.Fatalf("read 1 failed: %v", err)
	}
	var text1 strings.Builder
	for _, c := range res1.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			text1.WriteString(tb.Text + "\n")
		}
	}
	s1 := text1.String()
	if !strings.Contains(s1, "Nested web guidelines.") {
		t.Fatalf("expected nested AGENTS.md in read result:\n%s", s1)
	}
	if !strings.Contains(s1, `trust="untrusted"`) || !strings.Contains(s1, "Use semantic tokens only.") {
		t.Fatalf("expected untrusted path-scoped rule in read result:\n%s", s1)
	}

	// 3. Second read or edit on same file does NOT duplicate the already-injected rule or nested AGENTS.md.
	res2, err := readTool.Execute(context.Background(), json.RawMessage(`{"path":"web/ui/Card.tsx"}`), nil)
	if err != nil {
		t.Fatalf("read 2 failed: %v", err)
	}
	for _, c := range res2.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			if strings.Contains(tb.Text, "Use semantic tokens only.") || strings.Contains(tb.Text, "Nested web guidelines.") {
				t.Fatalf("duplicate lazy context injected on second read:\n%s", tb.Text)
			}
		}
	}

	// 4. After reading, WriteTool succeeds without overwrite: true!
	if _, err := writeTool.Execute(context.Background(), json.RawMessage(`{"path":"web/ui/Card.tsx","content":"export const Card = () => <span />;\n"}`), nil); err != nil {
		t.Fatalf("write after read should succeed: %v", err)
	}

	// 5. EditTool also injects path-scoped rules when editing a newly matched file first.
	goRulePath := filepath.Join(ws, ".indirect", "rules", "go-rules.md")
	if err := os.WriteFile(goRulePath, []byte("---\nglobs: [\"**/*.go\"]\n---\nCheck Go errors.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	goFile := filepath.Join(ws, "main.go")
	if err := os.WriteFile(goFile, []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, refreshedRules := w.buildSystemPromptPartsWithRules(DaemonConfig{}, w.snap.options, "", "")
	w.pathRuleMatcher.UpdateRules(refreshedRules.PathRules)

	editRes, err := editTool.Execute(context.Background(), json.RawMessage(`{"path":"main.go","edits":[{"old_text":"func main() {}","new_text":"func main() { _ = 1 }"}]}`), nil)
	if err != nil {
		t.Fatalf("edit failed: %v", err)
	}
	var editText strings.Builder
	for _, c := range editRes.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			editText.WriteString(tb.Text)
		}
	}
	if !strings.Contains(editText.String(), `trust="untrusted"`) || !strings.Contains(editText.String(), "Check Go errors.") {
		t.Fatalf("expected untrusted path-scoped rule on edit result:\n%s", editText.String())
	}
}

func TestSwarmWorkerIdentityLivesInSystemDynamicNotStatic(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	coord := &turnBridge{sessionCWD: ws, snap: workerSnapshot{options: SessionOptions{Mode: "agentic"}}}
	worker := &turnBridge{
		sessionCWD: ws,
		snap: workerSnapshot{
			options:     SessionOptions{Mode: "agentic"},
			sessionKind: SessionKindSwarmWorker,
			agentName:   "worker-a",
			addedBy:     "coordinator",
		},
	}
	pCoord, _, _ := coord.buildSystemPromptPartsWithRules(DaemonConfig{}, coord.snap.options, "", "")
	pWorker, _, _ := worker.buildSystemPromptPartsWithRules(DaemonConfig{}, worker.snap.options, "", "")
	if pCoord.Static != pWorker.Static {
		t.Fatalf("Static system block drifted for swarm worker:\ncoord=%q\nworker=%q", pCoord.Static, pWorker.Static)
	}
	if !strings.Contains(pWorker.Dynamic, "Swarm Worker Identity") || !strings.Contains(pWorker.Dynamic, "worker-a") {
		t.Fatalf("Swarm Worker Identity missing from SystemDynamic:\n%s", pWorker.Dynamic)
	}
}

func TestIsPlanModeSnapshotSwitchesCleanlyWithSkills(t *testing.T) {
	t.Parallel()
	snapPlan := workerSnapshot{
		options: SessionOptions{Mode: "agentic"},
		skills:  map[string]skills.SessionSkill{"plan": {Active: true, Priority: 1}},
	}
	if !isPlanModeSnapshot(snapPlan) {
		t.Fatal("expected plan skill active -> isPlanModeSnapshot == true")
	}
	snapBuildAfterPlan := workerSnapshot{
		options:  SessionOptions{Mode: "agentic"},
		lastMode: "plan",
		skills:   map[string]skills.SessionSkill{"build": {Active: true, Priority: 1}},
	}
	if isPlanModeSnapshot(snapBuildAfterPlan) {
		t.Fatal("expected active build skill to override stale lastMode=plan")
	}
}
