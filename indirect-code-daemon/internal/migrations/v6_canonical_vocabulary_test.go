package migrations

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/filetrack"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/sessionstore"
)

func TestV6V2SegmentedWarmAndColdRoundTripAndIdempotent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	slotDir := t.TempDir()
	store := sessionstore.New(slotDir, sessionstore.WithWarmSegmentLimits(8*1024*1024, 2))
	sessionID := "sess-v2-full"

	oldBase := time.Now().Add(-14 * 24 * time.Hour).Unix()
	nowUnix := time.Now().Unix()

	legacyJSXMsg := strings.Join([]string{
		"Here is a legacy widget:",
		"```generative_ui",
		"placeholder: Loading chart",
		"@jsx",
		"export default function Chart() { return <div>ok</div>; }",
		"```",
		"",
		"And a bare id fence:",
		"```generative_ui",
		"  id: chart_1",
		"  placeholder: Chart",
		"```",
		"",
		"And an ancient headerless fence:",
		"```generative_ui",
		"const x = 1;",
		"```",
		"",
		"And a canonical fence:",
		"```generative_ui",
		"widget_id: keep_me",
		"```",
	}, "\n")

	turn1 := sessionstore.TurnWrite{
		TurnSeq:       1,
		CreatedAtUnix: oldBase,
		DiffBalloon: &filetrack.TurnChanges{
			TurnIndex: 1,
			Files:     []filetrack.ChangedFile{{Path: "a.go", Rel: "a.go", Status: "modified", Additions: 3}},
		},
		Messages: []provider.Message{
			{
				ID:        "m1",
				Role:      provider.RoleUser,
				TurnIndex: 1,
				Content: []provider.Content{
					provider.TextBlock{Text: v6LegacyCheckpointBlockPrefix + " Please record it."},
				},
			},
			{
				ID:             "m2",
				Role:           provider.RoleAssistant,
				TurnIndex:      1,
				AddedToolNames: []string{"exec_script", "python", "summary", "patch", "todowrite", "todoread", "bg_list", "bg_tail", "sleep", "mark_task_as_complete"},
				Content: []provider.Content{
					provider.TextBlock{Text: legacyJSXMsg},
					provider.ToolCallBlock{
						ID:        "tc_sum",
						Name:      "summary",
						Arguments: json.RawMessage(`{"for_user":"Built parser","for_me":"parser.go:10 ok"}`),
					},
					provider.ToolCallBlock{
						ID:        "tc_exec",
						Name:      "exec_script",
						Arguments: json.RawMessage(`{"script":"console.log(1)","args":["--fast"],"legacy_lang":"python"}`),
					},
					provider.ToolCallBlock{
						ID:        "tc_patch",
						Name:      "patch",
						Arguments: json.RawMessage(`{"path":"a.go","edits":[]}`),
					},
					provider.ToolCallBlock{
						ID:        "tc_todo",
						Name:      "todowrite",
						Arguments: json.RawMessage(`{"todos":[{"id":"1","content":"step","status":"pending"}]}`),
					},
				},
			},
			{
				ID:        "m3",
				Role:      provider.RoleTool,
				TurnIndex: 1,
				Content: []provider.Content{
					provider.ToolResultBlock{
						CallID: "tc_exec",
						Content: []provider.Content{
							provider.TextBlock{Text: `<tool_result type="ok" kind="exec_script">Background Task (python) finished</tool_result>`},
						},
						Details: map[string]any{
							"kind": "exec_script",
							"env":  map[string]any{"kind": "python"},
						},
					},
					provider.ToolResultBlock{
						CallID:  "tc_patch",
						IsError: true,
						Content: []provider.Content{
							provider.TextBlock{Text: `<tool_result type="error">` + v6LegacyCheckpointBlockPrefix + `</tool_result>`},
						},
					},
				},
			},
		},
	}

	turn2 := sessionstore.TurnWrite{
		TurnSeq:       2,
		CreatedAtUnix: oldBase + 60,
		Messages: []provider.Message{
			{
				ID:        "m4",
				Role:      provider.RoleUser,
				TurnIndex: 2,
				Meta: map[string]string{
					"summary_checkpoint": "true",
					"for_me":             "kept private note",
				},
				Content: []provider.Content{provider.TextBlock{Text: "checkpoint note"}},
			},
			{
				ID:        "m5",
				Role:      provider.RoleAssistant,
				TurnIndex: 2,
				Content: []provider.Content{
					provider.ToolCallBlock{
						ID:        "tc_await",
						Name:      "bg_await",
						Arguments: json.RawMessage(`{"max_wait_seconds":30,"waiting_for":"j1","reason":"Wait for build"}`),
					},
					provider.ToolCallBlock{
						ID:        "tc_bglist",
						Name:      "bg_list",
						Arguments: json.RawMessage(`{}`),
					},
				},
			},
		},
	}

	// Turn 3 rotates into a second (Warm) segment because warmMaxTurns == 2.
	turn3 := sessionstore.TurnWrite{
		TurnSeq:       3,
		CreatedAtUnix: nowUnix,
		DiffBalloon: &filetrack.TurnChanges{
			TurnIndex: 3,
			Files:     []filetrack.ChangedFile{{Path: "b.go", Rel: "b.go", Status: "modified", Additions: 7}},
		},
		Messages: []provider.Message{
			{
				ID:        "m6",
				Role:      provider.RoleAssistant,
				TurnIndex: 3,
				Content: []provider.Content{
					provider.ToolCallBlock{
						ID:        "tc_bgtail",
						Name:      "bg_tail",
						Arguments: json.RawMessage(`{"job_id":"j1"}`),
					},
					provider.ToolCallBlock{
						ID:        "tc_py_both",
						Name:      "python",
						Arguments: json.RawMessage(`{"code":"console.log(2)","script":"ignored.py","args":["x"],"legacy_lang":"python"}`),
					},
					provider.ToolCallBlock{
						ID:        "tc_msguser",
						Name:      "message_user",
						Arguments: json.RawMessage("{\"message\":\"See:\\n```generative_ui\\nid: w_msg\\n```\"}"),
					},
					provider.ToolCallBlock{
						ID:        "tc_finish",
						Name:      "mark_task_as_complete",
						Arguments: json.RawMessage("{\"final_message_to_user\":\"Done:\\n```generative_ui\\n@jsx\\nexport default () => null\\n```\"}"),
					},
				},
			},
		},
	}

	if _, err := store.AppendTurns(sessionID, []sessionstore.TurnWrite{turn1, turn2, turn3}); err != nil {
		t.Fatalf("AppendTurns: %v", err)
	}

	// Write legacy meta.json.
	metaObj := map[string]any{
		"kind":     "meta",
		"id":       sessionID,
		"cwd":      "/workspace/proj",
		"lastMode": "build",
		"options":  map[string]any{"mode": "plan", "access": "ask"},
		"bgTasks": []map[string]any{
			{"id": "j1", "kind": "exec_script", "status": "done"},
			{"id": "j2", "kind": "python", "status": "done"},
			{"id": "j3", "kind": "bash", "status": "done"},
		},
		"sessionGrants": []map[string]any{
			{"id": "g1", "effect": "allow", "kind": "tool", "pattern": "exec_script"},
			{"id": "g2", "effect": "allow", "kind": "tool", "pattern": "python"},
			{"id": "g3", "effect": "allow", "kind": "tool", "pattern": "run_code"},
			{"id": "g4", "effect": "deny", "kind": "tool", "pattern": "exec_script"},
			{"id": "g5", "effect": "allow", "kind": "tool", "pattern": "patch"},
			{"id": "g6", "effect": "allow", "kind": "tool", "pattern": "summary"},
			{"id": "g7", "effect": "allow", "kind": "tool", "pattern": "todowrite"},
			{"id": "g8", "effect": "allow", "kind": "tool", "pattern": "todoread"},
			{"id": "g9", "effect": "allow", "kind": "tool", "pattern": "bg_list"},
			{"id": "g10", "effect": "allow", "kind": "tool", "pattern": "bg_tail"},
			{"id": "g11", "effect": "allow", "kind": "exec", "pattern": "python"},
		},
	}
	metaBytes, _ := json.Marshal(metaObj)
	if err := store.WriteMeta(sessionID, metaBytes); err != nil {
		t.Fatalf("WriteMeta: %v", err)
	}

	// Age segment 1 (turns 1-2) to Cold seekable Zstd, keeping segment 2 (turn 3) Warm.
	aged, err := store.AgeSession(context.Background(), sessionID, sessionstore.AgePolicy{
		HotKeepTurns: 1,
		WarmMaxAge:   24 * time.Hour,
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatalf("AgeSession: %v", err)
	}
	if aged != 1 {
		t.Fatalf("aged segments = %d, want 1", aged)
	}

	preManifest, err := store.ReadManifest(sessionID)
	if err != nil {
		t.Fatalf("ReadManifest pre: %v", err)
	}
	if len(preManifest.Segments) != 2 || preManifest.Segments[0].Tier != sessionstore.TierCold || preManifest.Segments[1].Tier != sessionstore.TierWarm {
		t.Fatalf("expected 1 Cold + 1 Warm segment before v6, got %+v", preManifest.Segments)
	}

	// Apply + Verify v6.
	if err := applyV6(slotDir); err != nil {
		t.Fatalf("applyV6: %v", err)
	}
	if err := verifyV6(slotDir); err != nil {
		t.Fatalf("verifyV6: %v", err)
	}

	// Inspect round-tripped v2 session via a fresh Store instance.
	store2 := sessionstore.New(slotDir)
	postManifest, err := store2.ReadManifest(sessionID)
	if err != nil {
		t.Fatalf("ReadManifest post: %v", err)
	}
	if len(postManifest.Segments) != 2 {
		t.Fatalf("expected 2 segments post-v6, got %d", len(postManifest.Segments))
	}
	if postManifest.Segments[0].Tier != sessionstore.TierCold || !postManifest.Segments[0].Sealed {
		t.Fatalf("segment 0 must stay sealed Cold, got %+v", postManifest.Segments[0])
	}
	if postManifest.Segments[1].Tier != sessionstore.TierWarm {
		t.Fatalf("segment 1 must stay Warm, got %+v", postManifest.Segments[1])
	}

	idxEntries, err := store2.ReadTurnIndex(sessionID)
	if err != nil {
		t.Fatalf("ReadTurnIndex: %v", err)
	}
	if len(idxEntries) != 3 || idxEntries[0].TurnSeq != 1 || idxEntries[1].TurnSeq != 2 || idxEntries[2].TurnSeq != 3 {
		t.Fatalf("turn numbers corrupted: %+v", idxEntries)
	}

	msgs, balloons, err := store2.ReadTurnRange(sessionID, 1, 3)
	if err != nil {
		t.Fatalf("ReadTurnRange: %v", err)
	}
	if len(msgs) != 6 {
		t.Fatalf("expected 6 messages, got %d", len(msgs))
	}
	if len(balloons) != 2 || balloons[0].TurnIndex != 1 || balloons[1].TurnIndex != 3 {
		t.Fatalf("balloons corrupted: %+v", balloons)
	}

	// Check message 1 (user synthetic checkpoint block prefix)
	if tb := msgs[0].Content[0].(provider.TextBlock).Text; !strings.Contains(tb, v6CanonCheckpointBlockPrefix) || strings.Contains(tb, v6LegacyCheckpointBlockPrefix) {
		t.Fatalf("m1 text not migrated: %q", tb)
	}

	// Check message 2 (assistant: added_tool_names, widget fences, renamed calls & args)
	wantAdded := []string{"run_code", "checkpoint", "edit", "todo", "bg_check", "bg_await", "finish_entire_request"}
	if strings.Join(msgs[1].AddedToolNames, ",") != strings.Join(wantAdded, ",") {
		t.Fatalf("added_tool_names = %v, want %v", msgs[1].AddedToolNames, wantAdded)
	}
	asstText := msgs[1].Content[0].(provider.TextBlock).Text
	for _, want := range []string{"```jsx\nexport default function Chart()", "  widget_id: chart_1", "widget_id: keep_me"} {
		if !strings.Contains(asstText, want) {
			t.Fatalf("assistant text missing %q:\n%s", want, asstText)
		}
	}
	for _, gone := range []string{"@jsx", "  id: chart_1", "const x = 1;"} {
		if strings.Contains(asstText, gone) {
			t.Fatalf("assistant text still contains %q:\n%s", gone, asstText)
		}
	}
	tcSum := msgs[1].Content[1].(provider.ToolCallBlock)
	if tcSum.Name != "checkpoint" || !strings.Contains(string(tcSum.Arguments), `"status":"Built parser"`) || !strings.Contains(string(tcSum.Arguments), `"working_notes":"parser.go:10 ok"`) {
		t.Fatalf("checkpoint migration wrong: %s %s", tcSum.Name, string(tcSum.Arguments))
	}
	tcExec := msgs[1].Content[2].(provider.ToolCallBlock)
	if tcExec.Name != "run_code" || !strings.Contains(string(tcExec.Arguments), `"code":"console.log(1)"`) || strings.Contains(string(tcExec.Arguments), `"script"`) || strings.Contains(string(tcExec.Arguments), `"legacy_lang"`) || strings.Contains(string(tcExec.Arguments), `"args"`) {
		t.Fatalf("run_code migration wrong: %s %s", tcExec.Name, string(tcExec.Arguments))
	}
	tcPatch := msgs[1].Content[3].(provider.ToolCallBlock)
	if tcPatch.Name != "edit" {
		t.Fatalf("patch not renamed to edit: %s", tcPatch.Name)
	}
	tcTodo := msgs[1].Content[4].(provider.ToolCallBlock)
	if tcTodo.Name != "todo" || !strings.Contains(string(tcTodo.Arguments), `"items":`) || strings.Contains(string(tcTodo.Arguments), `"todos"`) {
		t.Fatalf("todo migration wrong: %s %s", tcTodo.Name, string(tcTodo.Arguments))
	}

	// Check message 3 (tool results: details.kind, details.env.kind, text replacements)
	tr0 := msgs[2].Content[0].(provider.ToolResultBlock)
	tr0Text := tr0.Content[0].(provider.TextBlock).Text
	if !strings.Contains(tr0Text, `kind="run_code"`) || !strings.Contains(tr0Text, "Background Task (run_code)") {
		t.Fatalf("tool_result text not migrated: %q", tr0Text)
	}
	detJSON, _ := json.Marshal(tr0.Details)
	if strings.Contains(string(detJSON), "exec_script") || strings.Contains(string(detJSON), "python") {
		t.Fatalf("tool_result details still contain legacy kind: %s", string(detJSON))
	}
	tr1Text := msgs[2].Content[1].(provider.ToolResultBlock).Content[0].(provider.TextBlock).Text
	if !strings.Contains(tr1Text, v6CanonCheckpointBlockPrefix) {
		t.Fatalf("tool_result checkpoint prefix not migrated: %q", tr1Text)
	}

	// Check message 4 (summary_checkpoint meta for_me -> working_notes)
	if msgs[3].Meta["working_notes"] != "kept private note" {
		t.Fatalf("meta working_notes = %q, want kept private note", msgs[3].Meta["working_notes"])
	}
	if _, hasOld := msgs[3].Meta["for_me"]; hasOld {
		t.Fatalf("meta for_me should be deleted: %+v", msgs[3].Meta)
	}

	// Check message 5 (bg_await reason -> summary, bg_list -> bg_check)
	tcAwait := msgs[4].Content[0].(provider.ToolCallBlock)
	if tcAwait.Name != "bg_await" || !strings.Contains(string(tcAwait.Arguments), `"summary":"Wait for build"`) || strings.Contains(string(tcAwait.Arguments), `"reason"`) {
		t.Fatalf("bg_await migration wrong: %s %s", tcAwait.Name, string(tcAwait.Arguments))
	}
	if got := msgs[4].Content[1].(provider.ToolCallBlock).Name; got != "bg_check" {
		t.Fatalf("bg_list -> %q, want bg_check", got)
	}

	// Check message 6 (Warm segment: bg_tail -> bg_check, python preserves code & strips script/args/legacy_lang, message_user & finish_entire_request widget fences)
	if got := msgs[5].Content[0].(provider.ToolCallBlock).Name; got != "bg_check" {
		t.Fatalf("bg_tail -> %q, want bg_check", got)
	}
	tcPyBoth := msgs[5].Content[1].(provider.ToolCallBlock)
	if tcPyBoth.Name != "run_code" || !strings.Contains(string(tcPyBoth.Arguments), `"code":"console.log(2)"`) || strings.Contains(string(tcPyBoth.Arguments), "ignored.py") {
		t.Fatalf("python with existing code wrong: %s %s", tcPyBoth.Name, string(tcPyBoth.Arguments))
	}
	tcMsgUser := msgs[5].Content[2].(provider.ToolCallBlock)
	if !strings.Contains(string(tcMsgUser.Arguments), `\nwidget_id: w_msg`) || strings.Contains(string(tcMsgUser.Arguments), `\nid: w_msg`) {
		t.Fatalf("message_user fence not migrated: %s", string(tcMsgUser.Arguments))
	}
	tcFinish := msgs[5].Content[3].(provider.ToolCallBlock)
	if tcFinish.Name != "finish_entire_request" || !strings.Contains(string(tcFinish.Arguments), "```jsx") || strings.Contains(string(tcFinish.Arguments), "@jsx") {
		t.Fatalf("finish_entire_request fence not migrated: %s %s", tcFinish.Name, string(tcFinish.Arguments))
	}

	// Check meta.json
	rawMeta, err := store2.ReadMeta(sessionID)
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	var gotMeta struct {
		LastMode string `json:"lastMode"`
		Options  struct {
			Mode string `json:"mode"`
		} `json:"options"`
		Skills map[string]struct {
			Priority int    `json:"priority"`
			Active   bool   `json:"active"`
			Usable   string `json:"usable"`
		} `json:"skills"`
		BgTasks []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"bgTasks"`
		SessionGrants []struct {
			Effect  string `json:"effect"`
			Kind    string `json:"kind"`
			Pattern string `json:"pattern"`
		} `json:"sessionGrants"`
	}
	if err := json.Unmarshal(rawMeta, &gotMeta); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}
	if gotMeta.Options.Mode != "agentic" || gotMeta.LastMode != "agentic" {
		t.Fatalf("modes not collapsed: options.mode=%q lastMode=%q", gotMeta.Options.Mode, gotMeta.LastMode)
	}
	if sk, ok := gotMeta.Skills["plan"]; !ok || !sk.Active || sk.Priority != 1 || sk.Usable != "ask" {
		t.Fatalf("expected active plan skill after mode collapse, got %+v", gotMeta.Skills)
	}
	for _, bt := range gotMeta.BgTasks {
		if bt.ID == "j1" || bt.ID == "j2" {
			if bt.Kind != "run_code" {
				t.Fatalf("bgTask %s kind = %q, want run_code", bt.ID, bt.Kind)
			}
		} else if bt.Kind != "bash" {
			t.Fatalf("bgTask %s kind = %q, want bash", bt.ID, bt.Kind)
		}
	}
	// Expected deduplicated grants: allow run_code, deny run_code, allow edit, allow checkpoint, allow todo, allow bg_check, allow exec python (7 total).
	if len(gotMeta.SessionGrants) != 7 {
		t.Fatalf("expected 7 deduplicated sessionGrants, got %d: %+v", len(gotMeta.SessionGrants), gotMeta.SessionGrants)
	}

	// Verify strict idempotency: second applyV6 writes NOTHING (same segment IDs & exact file contents).
	sessDir := filepath.Join(slotDir, "sessions", sessionID)
	beforeFiles := snapshotDir(t, sessDir)
	if err := applyV6(slotDir); err != nil {
		t.Fatalf("second applyV6: %v", err)
	}
	afterFiles := snapshotDir(t, sessDir)
	if len(beforeFiles) != len(afterFiles) {
		t.Fatalf("idempotency file count changed: %d -> %d", len(beforeFiles), len(afterFiles))
	}
	for k, v := range beforeFiles {
		if !bytes.Equal(v, afterFiles[k]) {
			t.Fatalf("idempotency violated for %s", k)
		}
	}
	if err := verifyV6(slotDir); err != nil {
		t.Fatalf("second verifyV6: %v", err)
	}
}

func TestV6FlatJSONLWALConfigAndRootRunners(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	rootDir := t.TempDir()
	slotDir := filepath.Join(rootDir, "slots", "a")
	sessionsDir := filepath.Join(slotDir, "sessions")
	runnersDir := filepath.Join(rootDir, "runners")
	if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(runnersDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Flat .jsonl with talk session outside Home + legacy turn.
	flatLines := strings.Join([]string{
		`{"v":1,"kind":"turn","turn":1,"messages":[{"role":"assistant","content":[{"id":"c1","name":"summary","arguments":{"for_user":"Step done","for_me":"note 1","status":"Canonical status"}}]}]}`,
		`{"v":1,"kind":"meta","id":"flat1","cwd":"/other/place","lastMode":"learning","options":{"mode":"talk"},"bgTasks":[{"id":"b1","kind":"exec_script"}]}`,
	}, "\n") + "\n"
	flatPath := filepath.Join(sessionsDir, "flat1.jsonl")
	if err := os.WriteFile(flatPath, []byte(flatLines), 0o600); err != nil {
		t.Fatal(err)
	}

	// WAL file covering all 5 WAL event types.
	walLines := strings.Join([]string{
		`{"v":1,"type":"header","header":{"turnIndex":1,"startedAt":100}}`,
		`{"v":1,"type":"msg","msg":{"role":"assistant","content":[{"id":"w1","name":"exec_script","arguments":{"script":"console.log(9)","legacy_lang":"python"}}]}}`,
		`{"v":1,"type":"bg_task","bgTask":{"id":"bg1","kind":"python","label":"run"}}`,
		`{"v":1,"type":"session_grants","sessionGrants":[{"id":"r1","effect":"allow","kind":"tool","pattern":"patch"},{"id":"r2","effect":"allow","kind":"tool","pattern":"edit"}]}`,
		`{"v":1,"type":"options","options":{"mode":"plan","access":"ask"}}`,
		`{"v":1,"type":"meta","lastMode":"build"}`,
	}, "\n") + "\n"
	walPath := filepath.Join(sessionsDir, "flat1.wal.jsonl")
	if err := os.WriteFile(walPath, []byte(walLines), 0o600); err != nil {
		t.Fatal(err)
	}

	// config.json with permission_rules + last_selection.mode.
	cfgJSON := `{
  "daemon_token": "tok_secret",
  "settings": {
    "permission_rules": [
      {"id": "p1", "effect": "allow", "kind": "tool", "pattern": "exec_script"},
      {"id": "p2", "effect": "allow", "kind": "tool", "pattern": "python"},
      {"id": "p3", "effect": "allow", "kind": "tool", "pattern": "summary"},
      {"id": "p4", "effect": "allow", "kind": "exec", "pattern": "python"}
    ]
  },
  "last_selection": {
    "model": "claude-sonnet",
    "mode": "build",
    "access": "auto"
  }
}`
	cfgPath := filepath.Join(slotDir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Root runner state files.
	runnerStatePath := filepath.Join(runnersDir, "job1.state.json")
	if err := os.WriteFile(runnerStatePath, []byte(`{"v":1,"jobId":"job1","kind":"exec_script","status":"done"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := applyV6(slotDir); err != nil {
		t.Fatalf("applyV6: %v", err)
	}
	if err := verifyV6(slotDir); err != nil {
		t.Fatalf("verifyV6: %v", err)
	}

	// Flat .jsonl checks: preserved non-empty canonical "status", moved "for_me" -> "working_notes", talk cwd -> home, lastMode -> agentic, bgTasks -> run_code.
	flatOut, _ := os.ReadFile(flatPath)
	flatStr := string(flatOut)
	for _, want := range []string{
		`"name":"checkpoint"`,
		`"status":"Canonical status"`,
		`"working_notes":"note 1"`,
		`"lastMode":"agentic"`,
		`"kind":"run_code"`,
	} {
		if !strings.Contains(flatStr, want) {
			t.Fatalf("flat jsonl missing %q:\n%s", want, flatStr)
		}
	}
	if strings.Contains(flatStr, `"for_user"`) || strings.Contains(flatStr, `"for_me"`) || strings.Contains(flatStr, `"learning"`) {
		t.Fatalf("flat jsonl still has legacy tokens:\n%s", flatStr)
	}
	var flatMeta struct {
		CWD string `json:"cwd"`
	}
	flatSplit := strings.Split(strings.TrimSpace(flatStr), "\n")
	if err := json.Unmarshal([]byte(flatSplit[1]), &flatMeta); err != nil || filepath.Clean(flatMeta.CWD) != filepath.Clean(home) {
		t.Fatalf("talk flat session cwd = %q, want %q", flatMeta.CWD, home)
	}

	// WAL checks.
	walOut, _ := os.ReadFile(walPath)
	walStr := string(walOut)
	for _, want := range []string{
		`"name":"run_code"`,
		`"code":"console.log(9)"`,
		`"kind":"run_code"`,
		`"pattern":"edit"`,
		`"mode":"agentic"`,
		`"lastMode":"agentic"`,
	} {
		if !strings.Contains(walStr, want) {
			t.Fatalf("wal missing %q:\n%s", want, walStr)
		}
	}
	if strings.Contains(walStr, `"patch"`) || strings.Contains(walStr, `"plan"`) || strings.Contains(walStr, `"build"`) {
		t.Fatalf("wal still has legacy tokens:\n%s", walStr)
	}
	// Verify session_grants deduplicated to 1 entry in WAL.
	if strings.Count(walStr, `"pattern":"edit"`) != 1 {
		t.Fatalf("expected deduplicated edit rule in WAL:\n%s", walStr)
	}

	// config.json checks.
	cfgOut, _ := os.ReadFile(cfgPath)
	var gotCfg struct {
		DaemonToken string `json:"daemon_token"`
		Settings    struct {
			PermissionRules []struct {
				Kind    string `json:"kind"`
				Pattern string `json:"pattern"`
			} `json:"permission_rules"`
		} `json:"settings"`
		LastSelection struct {
			Mode string `json:"mode"`
		} `json:"last_selection"`
	}
	if err := json.Unmarshal(cfgOut, &gotCfg); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	if gotCfg.DaemonToken != "tok_secret" {
		t.Fatalf("config fields lost: %+v", gotCfg)
	}
	if gotCfg.LastSelection.Mode != "agentic" {
		t.Fatalf("last_selection.mode = %q, want agentic", gotCfg.LastSelection.Mode)
	}
	if len(gotCfg.Settings.PermissionRules) != 3 {
		t.Fatalf("expected 3 deduplicated permission_rules, got %+v", gotCfg.Settings.PermissionRules)
	}

	// Root runner state check.
	runnerOut, _ := os.ReadFile(runnerStatePath)
	if !strings.Contains(string(runnerOut), `"kind":"run_code"`) {
		t.Fatalf("runner state not migrated: %s", string(runnerOut))
	}

	// Idempotent second run.
	beforeFlat := flatOut
	beforeWAL := walOut
	beforeCfg := cfgOut
	if err := applyV6(slotDir); err != nil {
		t.Fatalf("second applyV6: %v", err)
	}
	if got, _ := os.ReadFile(flatPath); !bytes.Equal(got, beforeFlat) {
		t.Fatal("flat jsonl modified on second run")
	}
	if got, _ := os.ReadFile(walPath); !bytes.Equal(got, beforeWAL) {
		t.Fatal("wal modified on second run")
	}
	if got, _ := os.ReadFile(cfgPath); !bytes.Equal(got, beforeCfg) {
		t.Fatal("config.json modified on second run")
	}
}

func TestV6HardlinkSafetyAcrossSiblingSlots(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	slotA := filepath.Join(root, "slotA")
	slotB := filepath.Join(root, "slotB")

	// Populate slotA with v2 session (Warm + Cold), flat .jsonl, .wal.jsonl, and config.json.
	storeA := sessionstore.New(slotA, sessionstore.WithWarmSegmentLimits(8*1024*1024, 1))
	oldTS := time.Now().Add(-10 * 24 * time.Hour).Unix()
	if _, err := storeA.AppendTurns("s1", []sessionstore.TurnWrite{
		{
			TurnSeq:       1,
			CreatedAtUnix: oldTS,
			Messages: []provider.Message{{
				ID:   "m1",
				Role: provider.RoleAssistant,
				Content: []provider.Content{
					provider.ToolCallBlock{ID: "t1", Name: "exec_script", Arguments: json.RawMessage(`{"script":"1+1"}`)},
				},
			}},
		},
		{
			TurnSeq:       2,
			CreatedAtUnix: time.Now().Unix(),
			Messages: []provider.Message{{
				ID:   "m2",
				Role: provider.RoleAssistant,
				Content: []provider.Content{
					provider.ToolCallBlock{ID: "t2", Name: "summary", Arguments: json.RawMessage(`{"for_user":"hi","for_me":"note"}`)},
				},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := storeA.WriteMeta("s1", []byte(`{"id":"s1","options":{"mode":"build"},"bgTasks":[{"id":"b1","kind":"exec_script"}]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := storeA.AgeSession(context.Background(), "s1", sessionstore.AgePolicy{HotKeepTurns: 1, WarmMaxAge: time.Hour, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slotA, "sessions", "flat.jsonl"), []byte(`{"v":1,"kind":"turn","turn":1,"messages":[{"role":"assistant","content":[{"id":"f1","name":"patch","arguments":{}}]}]}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slotA, "sessions", "flat.wal.jsonl"), []byte(`{"v":1,"type":"options","options":{"mode":"plan"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slotA, "config.json"), []byte(`{"last_selection":{"mode":"build"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Mirror slotA -> slotB via OS hardlinks (mimicking copyToSlot).
	hardlinkTree(t, slotA, slotB)
	snapBefore := snapshotTree(t, slotA)

	if err := applyV6(slotB); err != nil {
		t.Fatalf("applyV6(slotB): %v", err)
	}
	if err := verifyV6(slotB); err != nil {
		t.Fatalf("verifyV6(slotB): %v", err)
	}

	// slotA MUST be 100% unchanged byte-for-byte!
	snapAfter := snapshotTree(t, slotA)
	if len(snapBefore) != len(snapAfter) {
		t.Fatalf("slotA file count mutated through hardlink: %d -> %d", len(snapBefore), len(snapAfter))
	}
	for rel, orig := range snapBefore {
		if !bytes.Equal(orig, snapAfter[rel]) {
			t.Fatalf("hardlink mutation detected in sibling slotA file %s!", rel)
		}
	}
}

func TestHasSessionArtifactsCoversV2WALAndConfig(t *testing.T) {
	t.Parallel()

	// Empty slot: false
	empty := t.TempDir()
	if hasSessionArtifacts(empty) {
		t.Fatal("empty slot must return false")
	}

	// v2-only dir with meta.json -> true, and unstamped Migrate runs full chain through v6!
	v2Slot := t.TempDir()
	v2Dir := filepath.Join(v2Slot, "sessions", "s-v2")
	if err := os.MkdirAll(v2Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v2Dir, "meta.json"), []byte(`{"id":"s-v2","options":{"mode":"build"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !hasSessionArtifacts(v2Slot) {
		t.Fatal("v2-only session dir must be detected by hasSessionArtifacts")
	}
	applied, err := Migrate(v2Slot)
	if err != nil {
		t.Fatalf("Migrate on unstamped v2 slot: %v", err)
	}
	if len(applied) != CurrentVersion-1 || applied[len(applied)-1] != CurrentVersion {
		t.Fatalf("unstamped v2 slot must run full chain, applied = %v", applied)
	}
	gotMeta, _ := os.ReadFile(filepath.Join(v2Dir, "meta.json"))
	if !strings.Contains(string(gotMeta), `"mode":"agentic"`) {
		t.Fatalf("v2 meta.json not migrated: %s", string(gotMeta))
	}

	// v2-only dir with manifest.json -> true
	v2ManifestSlot := t.TempDir()
	v2MDir := filepath.Join(v2ManifestSlot, "sessions", "s-m")
	if err := os.MkdirAll(v2MDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v2MDir, "manifest.json"), []byte(`{"version":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !hasSessionArtifacts(v2ManifestSlot) {
		t.Fatal("v2 manifest-only dir must be detected")
	}

	// WAL-only slot -> true
	walSlot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(walSlot, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(walSlot, "sessions", "s1.wal.jsonl"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !hasSessionArtifacts(walSlot) {
		t.Fatal("wal-only slot must be detected")
	}

	// config.json-only slot -> true
	cfgSlot := t.TempDir()
	if err := os.WriteFile(filepath.Join(cfgSlot, "config.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !hasSessionArtifacts(cfgSlot) {
		t.Fatal("config.json-only slot must be detected")
	}
}

func TestVerifyV6RejectsRemainingLegacyState(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(slotDir string)
	}{
		{
			name: "legacy config rule",
			setup: func(slotDir string) {
				_ = os.WriteFile(filepath.Join(slotDir, "config.json"), []byte(`{"settings":{"permission_rules":[{"kind":"tool","pattern":"exec_script","effect":"allow"}]}}`), 0o600)
			},
		},
		{
			name: "legacy config last_selection mode",
			setup: func(slotDir string) {
				_ = os.WriteFile(filepath.Join(slotDir, "config.json"), []byte(`{"last_selection":{"mode":"plan"}}`), 0o600)
			},
		},
		{
			name: "legacy tool call in flat jsonl",
			setup: func(slotDir string) {
				_ = os.MkdirAll(filepath.Join(slotDir, "sessions"), 0o700)
				_ = os.WriteFile(filepath.Join(slotDir, "sessions", "s1.jsonl"), []byte(`{"kind":"turn","messages":[{"role":"assistant","content":[{"id":"1","name":"summary","arguments":{}}]}]}`), 0o600)
			},
		},
		{
			name: "legacy widget fence in flat jsonl",
			setup: func(slotDir string) {
				_ = os.MkdirAll(filepath.Join(slotDir, "sessions"), 0o700)
				_ = os.WriteFile(filepath.Join(slotDir, "sessions", "s1.jsonl"), []byte("{\"kind\":\"turn\",\"messages\":[{\"role\":\"assistant\",\"content\":[{\"text\":\"```generative_ui\\nid: foo\\n```\"}]}]}"), 0o600)
			},
		},
		{
			name: "legacy checkpoint prefix in flat jsonl",
			setup: func(slotDir string) {
				_ = os.MkdirAll(filepath.Join(slotDir, "sessions"), 0o700)
				_ = os.WriteFile(filepath.Join(slotDir, "sessions", "s1.jsonl"), []byte(`{"kind":"turn","messages":[{"role":"user","content":[{"text":"`+v6LegacyCheckpointBlockPrefix+`"}]}]}`), 0o600)
			},
		},
		{
			name: "legacy queue options mode in v2 meta.json",
			setup: func(slotDir string) {
				v2 := filepath.Join(slotDir, "sessions", "s-q")
				_ = os.MkdirAll(v2, 0o700)
				_ = os.WriteFile(filepath.Join(v2, "meta.json"), []byte(`{"id":"s-q","options":{"mode":"agentic"},"queue":[{"id":"q1","text":"hi","options":{"mode":"plan"}}]}`), 0o600)
			},
		},
		{
			name: "legacy queue options mode in wal",
			setup: func(slotDir string) {
				_ = os.MkdirAll(filepath.Join(slotDir, "sessions"), 0o700)
				_ = os.WriteFile(filepath.Join(slotDir, "sessions", "s1.wal.jsonl"), []byte(`{"v":1,"type":"queue","queue":[{"id":"q1","text":"hi","options":{"mode":"learning"}}]}`+"\n"), 0o600)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slotDir := t.TempDir()
			tc.setup(slotDir)
			if err := verifyV6(slotDir); err == nil {
				t.Fatalf("expected verifyV6 to fail for %s", tc.name)
			}
		})
	}
}

func TestV6EdgeCasesOuterCodeFencesQueueFlatRootRunnersAndScopedToolResultKind(t *testing.T) {
	t.Parallel()

	// 6a: Outer non-generative_ui markdown code fences (````markdown and ~~~md)
	// pass interior literal ```generative_ui examples through verbatim, and an
	// @jsx widget whose body quotes a literal ```generative_ui fence migrates
	// once and stays strictly idempotent on pass 2 (and passes verifyV6).
	docWithQuotedFence := strings.Join([]string{
		"Documentation example:",
		"````markdown",
		"```generative_ui",
		"id: quoted_doc_only",
		"```",
		"````",
		"",
		"Tilde example:",
		"~~~md",
		"```generative_ui",
		"const quoted = 1;",
		"```",
		"~~~",
	}, "\n")
	if got, changed := migrateLegacyWidgetFencesV6(docWithQuotedFence); changed || got != docWithQuotedFence {
		t.Fatalf("outer non-generative_ui code fences must not be modified: changed=%v\ngot:\n%s", changed, got)
	}

	jsxQuotingWidget := strings.Join([]string{
		"Legacy @jsx documenting a widget:",
		"````generative_ui",
		"@jsx",
		"export default function Docs() {",
		"  return <pre>{`",
		"```generative_ui",
		"id: inner_literal",
		"```",
		"`}</pre>;",
		"}",
		"````",
	}, "\n")
	migratedJSX, changed1 := migrateLegacyWidgetFencesV6(jsxQuotingWidget)
	if !changed1 || !strings.Contains(migratedJSX, "````jsx\nexport default function Docs()") || !strings.Contains(migratedJSX, "id: inner_literal") {
		t.Fatalf("unexpected @jsx migration result (changed=%v):\n%s", changed1, migratedJSX)
	}
	if secondPass, changed2 := migrateLegacyWidgetFencesV6(migratedJSX); changed2 || secondPass != migratedJSX {
		t.Fatalf("@jsx widget containing literal ```generative_ui failed idempotency (changed=%v):\n%s", changed2, secondPass)
	}

	// Nit #1: kind="exec_script" / kind="python" replacement is scoped strictly
	// to the opening <tool_result ...> tag — file-read bodies quoting Go code
	// stay untouched.
	fileReadQuotingCode := `<tool_result type="ok" page="1-5/5">` + "\n" +
		`if strings.Contains(next, ` + "`" + `kind="exec_script"` + "`" + `) || strings.Contains(next, ` + "`" + `kind="python"` + "`" + `) {}` + "\n" +
		`</tool_result>`
	if got, changed := transformV6ToolResultText(fileReadQuotingCode); changed || got != fileReadQuotingCode {
		t.Fatalf("file-read body quoting kind=\"exec_script\"/kind=\"python\" must stay untouched: changed=%v\ngot:\n%s", changed, got)
	}
	openingTagLegacy := `<tool_result type="ok" kind="exec_script">` + "\n" +
		`quoted body keeps kind="python" verbatim` + "\n" +
		`</tool_result>`
	gotTag, changedTag := transformV6ToolResultText(openingTagLegacy)
	if !changedTag || !strings.HasPrefix(gotTag, `<tool_result type="ok" kind="run_code">`) || !strings.Contains(gotTag, `quoted body keeps kind="python" verbatim`) {
		t.Fatalf("expected only opening tag kind attr rewritten, got (changed=%v):\n%s", changedTag, gotTag)
	}

	// 6b + 6c: Standalone flat-root --data-dir slot with <slotDir>/runners/*.state.json,
	// queue[].options.mode in v2 meta.json, flat .jsonl meta, and WAL queue events,
	// plus assistant text containing both outer-fenced literal ```generative_ui and
	// a quoted-code file-read tool result.
	slotDir := t.TempDir()
	sessionsDir := filepath.Join(slotDir, "sessions")
	v2Dir := filepath.Join(sessionsDir, "s-queue")
	flatRunnersDir := filepath.Join(slotDir, "runners")
	if err := os.MkdirAll(v2Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(flatRunnersDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// v2 meta.json with queued items in build/plan/learning modes + talk preserved.
	v2Meta := `{"id":"s-queue","options":{"mode":"agentic"},"queue":[{"id":"q1","text":"a","options":{"mode":"build"}},{"id":"q2","text":"b","options":{"mode":"plan"}},{"id":"q3","text":"c","options":{"mode":"learning"}},{"id":"q4","text":"d","options":{"mode":"talk"}}]}`
	if err := os.WriteFile(filepath.Join(v2Dir, "meta.json"), []byte(v2Meta), 0o600); err != nil {
		t.Fatal(err)
	}

	// WAL with queue event containing legacy modes.
	walQueue := `{"v":1,"type":"queue","queue":[{"id":"wq1","text":"w","options":{"mode":"plan"}},{"id":"wq2","text":"w2","options":{"mode":"build"}}]}` + "\n"
	if err := os.WriteFile(filepath.Join(v2Dir, "s-queue.wal.jsonl"), []byte(walQueue), 0o600); err != nil {
		t.Fatal(err)
	}

	// Flat .jsonl with assistant outer-fenced widget doc + file-read quoting kind="exec_script" + meta queue.
	asstMsgJSON, _ := json.Marshal(map[string]any{
		"v": 1, "kind": "turn", "turn": 1,
		"messages": []map[string]any{
			{"role": "assistant", "content": []map[string]any{{"text": docWithQuotedFence}, {"text": jsxQuotingWidget}}},
			{"role": "tool", "content": []map[string]any{{"call_id": "c_read", "content": []map[string]any{{"text": fileReadQuotingCode}}}}},
		},
	})
	flatMetaLine := `{"v":1,"kind":"meta","id":"flatq","options":{"mode":"agentic"},"queue":[{"id":"fq1","text":"q","options":{"mode":"learning"}}]}`
	flatPath := filepath.Join(sessionsDir, "flatq.jsonl")
	if err := os.WriteFile(flatPath, append(append(asstMsgJSON, '\n'), []byte(flatMetaLine+"\n")...), 0o600); err != nil {
		t.Fatal(err)
	}

	// Standalone flat-root runners/*.state.json (<slotDir>/runners, NOT under slots/<slot>).
	runnerStatePath := filepath.Join(flatRunnersDir, "flat_job.state.json")
	if err := os.WriteFile(runnerStatePath, []byte(`{"v":1,"jobId":"flat_job","kind":"python","status":"done"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := applyV6(slotDir); err != nil {
		t.Fatalf("applyV6: %v", err)
	}
	if err := verifyV6(slotDir); err != nil {
		t.Fatalf("verifyV6: %v", err)
	}

	// Verify v2 meta queue modes rewritten (build/plan/learning -> agentic; talk preserved).
	gotV2Meta, _ := os.ReadFile(filepath.Join(v2Dir, "meta.json"))
	var parsedV2 struct {
		Queue []struct {
			ID      string `json:"id"`
			Options struct {
				Mode string `json:"mode"`
			} `json:"options"`
		} `json:"queue"`
	}
	if err := json.Unmarshal(gotV2Meta, &parsedV2); err != nil {
		t.Fatalf("unmarshal v2 meta: %v", err)
	}
	wantModes := []string{"agentic", "agentic", "agentic", "talk"}
	if len(parsedV2.Queue) != len(wantModes) {
		t.Fatalf("v2 meta queue len = %d, want %d", len(parsedV2.Queue), len(wantModes))
	}
	for i, want := range wantModes {
		if parsedV2.Queue[i].Options.Mode != want {
			t.Fatalf("v2 meta queue[%d].options.mode = %q, want %q", i, parsedV2.Queue[i].Options.Mode, want)
		}
	}

	// Verify WAL queue modes rewritten.
	gotWAL, _ := os.ReadFile(filepath.Join(v2Dir, "s-queue.wal.jsonl"))
	if strings.Contains(string(gotWAL), `"plan"`) || strings.Contains(string(gotWAL), `"build"`) || strings.Count(string(gotWAL), `"mode":"agentic"`) != 2 {
		t.Fatalf("wal queue not rewritten: %s", string(gotWAL))
	}

	// Verify flat-root runner state rewritten.
	gotRunner, _ := os.ReadFile(runnerStatePath)
	if !strings.Contains(string(gotRunner), `"kind":"run_code"`) {
		t.Fatalf("flat-root runner state not migrated: %s", string(gotRunner))
	}

	// Verify file-read body quoting kind="exec_script" stayed intact in flatq.jsonl.
	gotFlat, _ := os.ReadFile(flatPath)
	if !strings.Contains(string(gotFlat), `kind=\"exec_script\"`) || !strings.Contains(string(gotFlat), `id: quoted_doc_only`) {
		t.Fatalf("flatq.jsonl unexpectedly altered quoted code or outer fence:\n%s", string(gotFlat))
	}

	// Verify strict idempotency on second run.
	if err := applyV6(slotDir); err != nil {
		t.Fatalf("second applyV6: %v", err)
	}
	if got2, _ := os.ReadFile(flatPath); !bytes.Equal(got2, gotFlat) {
		t.Fatal("flatq.jsonl modified on second applyV6 run")
	}
	if err := verifyV6(slotDir); err != nil {
		t.Fatalf("second verifyV6: %v", err)
	}
}

func snapshotDir(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string][]byte, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = b
	}
	return out
}

func hardlinkTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		return os.Link(path, target)
	})
	if err != nil {
		t.Fatalf("hardlinkTree: %v", err)
	}
}

func snapshotTree(t *testing.T, root string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[rel] = b
		return nil
	})
	if err != nil {
		t.Fatalf("snapshotTree: %v", err)
	}
	return out
}
