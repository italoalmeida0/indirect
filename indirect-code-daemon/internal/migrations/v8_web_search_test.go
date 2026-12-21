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

	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/sessionstore"
	"indirect/indirect-code-daemon/packages/skills"
)

func TestMigrateV8WebSearchFullRoundTripAndIdempotent(t *testing.T) {
	t.Parallel()
	slotDir := t.TempDir()

	// Stamp v7 so Migrate runs only v8.
	if err := os.WriteFile(filepath.Join(slotDir, "storage_version.json"), []byte(`{"version": 7}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. V2 segmented session with both Cold (turn 1) and Warm (turn 2) segments,
	//    legacy meta.json sessionGrants/session_grants, and session WAL.
	store := sessionstore.New(slotDir, sessionstore.WithWarmSegmentLimits(8*1024*1024, 1))
	sessionID := "sess-v8-full"
	oldTS := time.Now().Add(-10 * 24 * time.Hour).Unix()
	nowTS := time.Now().Unix()

	turnCold := sessionstore.TurnWrite{
		TurnSeq:       1,
		CreatedAtUnix: oldTS,
		Messages: []provider.Message{
			{
				ID:             "m1",
				Role:           provider.RoleAssistant,
				TurnIndex:      1,
				AddedToolNames: []string{"search_web", "fetch_url"},
				Content: []provider.Content{
					provider.ToolCallBlock{
						ID:        "tc_cold",
						Name:      "search_web",
						Arguments: json.RawMessage(`{"query":"golang generics","count":5,"offset":2}`),
					},
				},
			},
		},
	}
	turnWarm := sessionstore.TurnWrite{
		TurnSeq:       2,
		CreatedAtUnix: nowTS,
		Messages: []provider.Message{
			{
				ID:        "m2",
				Role:      provider.RoleAssistant,
				TurnIndex: 2,
				Content: []provider.Content{
					provider.ToolCallBlock{
						ID:        "tc_warm_both",
						Name:      "search_web",
						Arguments: json.RawMessage(`{"query":"solidjs","count":3,"max_results":8}`),
					},
					provider.ToolCallBlock{
						ID:        "tc_other",
						Name:      "fetch_url",
						Arguments: json.RawMessage(`{"url":"https://go.dev"}`),
					},
				},
			},
		},
	}
	if _, err := store.AppendTurns(sessionID, []sessionstore.TurnWrite{turnCold, turnWarm}); err != nil {
		t.Fatalf("AppendTurns: %v", err)
	}

	metaBytes := []byte(`{"kind":"meta","id":"sess-v8-full","sessionGrants":[{"id":"g1","effect":"allow","kind":"tool","pattern":"Search_Web"},{"id":"g2","effect":"allow","kind":"tool","pattern":"web_search"},{"id":"g3","effect":"deny","kind":"tool","pattern":"search_web"},{"id":"g4","effect":"allow","kind":"net","pattern":"search_web"}],"session_grants":[{"id":"g5","effect":"allow","kind":"tool","pattern":"search_web"}]}`)
	if err := store.WriteMeta(sessionID, metaBytes); err != nil {
		t.Fatalf("WriteMeta: %v", err)
	}

	// Age segment 1 (turn 1) to Cold seekable Zstd, leaving segment 2 (turn 2) Warm.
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

	// Session-scoped WAL inside sessions/<id>/.
	sessWALPath := filepath.Join(slotDir, "sessions", sessionID, "turn.wal.jsonl")
	sessWAL := strings.Join([]string{
		`{"v":1,"type":"msg","msg":{"role":"assistant","content":[{"id":"w1","name":"search_web","input":{"query":"wal query","count":4}}]}}`,
		`{"v":1,"type":"session_grants","sessionGrants":[{"id":"wg1","effect":"allow","kind":"tool","pattern":"search_web"}]}`,
		`{"v":1,"type":"session_grants","session_grants":[{"id":"wg2","effect":"deny","kind":"tool","pattern":"SEARCH_WEB"}]}`,
	}, "\n") + "\n"
	if err := os.WriteFile(sessWALPath, []byte(sessWAL), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Flat legacy JSONL session + root WAL.
	flatPath := filepath.Join(slotDir, "sessions", "flat-s1.jsonl")
	flatContent := strings.Join([]string{
		`{"v":1,"kind":"turn","turn":1,"messages":[{"role":"assistant","added_tool_names":["search_web","web_search"],"content":[{"id":"f1","name":"search_web","arguments":{"query":"flat q","count":7}}]}]}`,
		`{"v":1,"kind":"meta","id":"flat-s1","sessionGrants":[{"id":"fg1","effect":"allow","kind":"tool","pattern":"search_web"}]}`,
	}, "\n") + "\n"
	if err := os.WriteFile(flatPath, []byte(flatContent), 0o600); err != nil {
		t.Fatal(err)
	}

	rootWALPath := filepath.Join(slotDir, "sessions", "flat-s1.wal.jsonl")
	rootWAL := `{"v":1,"type":"msg","msg":{"role":"assistant","content":[{"id":"rw1","name":"search_web","arguments":{"query":"root wal","count":6}}]}}` + "\n"
	if err := os.WriteFile(rootWALPath, []byte(rootWAL), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Slot config.json with both snake_case and camelCase permission rules.
	cfgPath := filepath.Join(slotDir, "config.json")
	cfgContent := `{
  "settings": {
    "permission_rules": [
      {"id": "r1", "effect": "allow", "kind": "tool", "pattern": "search_web"},
      {"id": "r2", "effect": "allow", "kind": "tool", "pattern": "web_search"},
      {"id": "r3", "effect": "deny", "kind": "tool", "pattern": "SEARCH_WEB"},
      {"id": "r4", "effect": "allow", "kind": "net", "pattern": "search_web"}
    ],
    "permissionRules": [
      {"id": "r5", "effect": "allow", "kind": "tool", "pattern": "search_web"}
    ]
  }
}`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// 4. User skills/*.js covering bare, double-quoted, single-quoted keys,
	//    nested blocks, comments, prose body preservation, and non-JS skip.
	skillsDir := filepath.Join(slotDir, "skills")
	if err := os.MkdirAll(skillsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	skillBare := `// Comment mentioning search_web: "yolo" must stay untouched.
export default {
  name: "research_bare",
  description: "Docs mention search_web safely",
  permissions: {
    search_web: "yolo",
    fetch_url: "ask",
    // search_web: "commented"
    /* "search_web": "block" */
  },
  body: ` + "`" + `Keep prose permissions: { search_web: "yolo" } intact.` + "`" + `,
};
`
	skillQuoted := `export default {
  name: "research_quoted",
  description: "Quoted keys",
  "permissions": {
    "search_web": { policy: "ask", args: { query: "yolo" } },
    'search_web': "deny",
  },
  body: "Use web search carefully.",
};
`
	skillUntouched := `export default {
  name: "already_clean",
  description: "Already canonical",
  permissions: {
    web_search: "yolo",
  },
  body: "All clean.",
};
`
	skillNotes := `Non-JS file with permissions: { search_web: "yolo" } stays untouched.`

	for name, content := range map[string]string{
		"bare.js":      skillBare,
		"quoted.js":    skillQuoted,
		"clean.js":     skillUntouched,
		"readme.notes": skillNotes,
	} {
		if err := os.WriteFile(filepath.Join(skillsDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Run v7 -> CurrentVersion migration (includes v8).
	applied, err := Migrate(slotDir)
	if err != nil {
		t.Fatalf("Migrate v7->v%d failed: %v", CurrentVersion, err)
	}
	if len(applied) != CurrentVersion-7 || applied[0] != 8 || applied[len(applied)-1] != CurrentVersion {
		t.Fatalf("applied = %v, want chain 8..%d", applied, CurrentVersion)
	}
	if v, err := StoredVersion(slotDir); err != nil || v != CurrentVersion {
		t.Fatalf("StoredVersion = %d (err=%v), want %d", v, err, CurrentVersion)
	}

	// Verify Cold + Warm v2 segments were rewritten and remain readable via a fresh sessionstore.
	store2 := sessionstore.New(slotDir)
	postManifest, err := store2.ReadManifest(sessionID)
	if err != nil {
		t.Fatalf("ReadManifest post: %v", err)
	}
	if len(postManifest.Segments) != 2 || postManifest.Segments[0].Tier != sessionstore.TierCold || postManifest.Segments[1].Tier != sessionstore.TierWarm {
		t.Fatalf("expected 1 Cold + 1 Warm segment post-v8, got %+v", postManifest.Segments)
	}
	visited, _, err := store2.ReadTurnRange(sessionID, 1, 2)
	if err != nil {
		t.Fatalf("ReadTurnRange: %v", err)
	}
	if len(visited) != 2 {
		t.Fatalf("visited %d messages, want 2", len(visited))
	}
	if len(visited[0].AddedToolNames) != 2 || visited[0].AddedToolNames[0] != "web_search" {
		t.Fatalf("cold AddedToolNames = %v, want [web_search fetch_url]", visited[0].AddedToolNames)
	}
	coldCall := visited[0].Content[0].(provider.ToolCallBlock)
	if coldCall.Name != "web_search" {
		t.Fatalf("cold tool call name = %q, want web_search", coldCall.Name)
	}
	var coldArgs map[string]any
	if err := json.Unmarshal(coldCall.Arguments, &coldArgs); err != nil {
		t.Fatalf("unmarshal cold args: %v", err)
	}
	if coldArgs["max_results"] != float64(5) || coldArgs["count"] != nil || coldArgs["offset"] != float64(2) {
		t.Fatalf("cold args = %#v, want max_results=5, offset=2, no count", coldArgs)
	}

	warmCall := visited[1].Content[0].(provider.ToolCallBlock)
	if warmCall.Name != "web_search" {
		t.Fatalf("warm tool call name = %q, want web_search", warmCall.Name)
	}
	var warmArgs map[string]any
	if err := json.Unmarshal(warmCall.Arguments, &warmArgs); err != nil {
		t.Fatalf("unmarshal warm args: %v", err)
	}
	if warmArgs["max_results"] != float64(8) || warmArgs["count"] != nil {
		t.Fatalf("warm args = %#v, want existing max_results=8 preserved and count removed", warmArgs)
	}

	// Verify meta.json deduplicated allow web_search while preserving deny web_search & non-tool net rule.
	gotMetaRaw, err := os.ReadFile(filepath.Join(slotDir, "sessions", sessionID, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var gotMeta struct {
		SessionGrants      []struct{ Effect, Kind, Pattern string } `json:"sessionGrants"`
		SessionGrantsSnake []struct{ Effect, Kind, Pattern string } `json:"session_grants"`
	}
	if err := json.Unmarshal(gotMetaRaw, &gotMeta); err != nil {
		t.Fatal(err)
	}
	if len(gotMeta.SessionGrants) != 3 {
		t.Fatalf("meta sessionGrants = %+v, want 3 (allow web_search deduped, deny web_search, net search_web)", gotMeta.SessionGrants)
	}
	if len(gotMeta.SessionGrantsSnake) != 1 || gotMeta.SessionGrantsSnake[0].Pattern != "web_search" {
		t.Fatalf("meta session_grants = %+v, want [web_search]", gotMeta.SessionGrantsSnake)
	}

	// Verify WALs & flat JSONL.
	for _, p := range []string{sessWALPath, flatPath, rootWALPath} {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		if strings.Contains(strings.ToLower(s), "search_web") {
			t.Fatalf("%s still contains search_web:\n%s", filepath.Base(p), s)
		}
		if !strings.Contains(s, `"web_search"`) || !strings.Contains(s, `"max_results"`) {
			t.Fatalf("%s missing canonical web_search/max_results:\n%s", filepath.Base(p), s)
		}
	}

	// Verify config.json.
	gotCfgRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var gotCfg struct {
		Settings struct {
			PermissionRules      []struct{ Effect, Kind, Pattern string } `json:"permission_rules"`
			PermissionRulesCamel []struct{ Effect, Kind, Pattern string } `json:"permissionRules"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(gotCfgRaw, &gotCfg); err != nil {
		t.Fatal(err)
	}
	if len(gotCfg.Settings.PermissionRules) != 3 {
		t.Fatalf("config permission_rules = %+v, want 3", gotCfg.Settings.PermissionRules)
	}
	if len(gotCfg.Settings.PermissionRulesCamel) != 1 || gotCfg.Settings.PermissionRulesCamel[0].Pattern != "web_search" {
		t.Fatalf("config permissionRules = %+v, want [web_search]", gotCfg.Settings.PermissionRulesCamel)
	}

	// Verify skills/*.js parse cleanly via packages/skills and preserve comments/prose/quotes.
	gotBare, err := os.ReadFile(filepath.Join(skillsDir, "bare.js"))
	if err != nil {
		t.Fatal(err)
	}
	sBare := string(gotBare)
	if !strings.Contains(sBare, `// Comment mentioning search_web: "yolo" must stay untouched.`) {
		t.Fatalf("bare.js header comment altered:\n%s", sBare)
	}
	if !strings.Contains(sBare, `// search_web: "commented"`) || !strings.Contains(sBare, `/* "search_web": "block" */`) {
		t.Fatalf("bare.js inline comments altered:\n%s", sBare)
	}
	if !strings.Contains(sBare, `Keep prose permissions: { search_web: "yolo" } intact.`) {
		t.Fatalf("bare.js body prose altered:\n%s", sBare)
	}
	skBare, err := skills.Parse("bare.js", gotBare)
	if err != nil {
		t.Fatalf("skills.Parse(bare.js): %v\n%s", err, sBare)
	}
	if skBare.Permissions["web_search"].Policy != skills.PolicyYolo {
		t.Fatalf("bare.js permissions = %+v, want web_search: yolo", skBare.Permissions)
	}

	gotQuoted, err := os.ReadFile(filepath.Join(skillsDir, "quoted.js"))
	if err != nil {
		t.Fatal(err)
	}
	sQuoted := string(gotQuoted)
	if !strings.Contains(sQuoted, `"web_search":`) || !strings.Contains(sQuoted, `'web_search':`) {
		t.Fatalf("quoted.js should preserve double/single quotes:\n%s", sQuoted)
	}
	if _, err := skills.Parse("quoted.js", gotQuoted); err != nil {
		t.Fatalf("skills.Parse(quoted.js): %v\n%s", err, sQuoted)
	}

	gotNotes, _ := os.ReadFile(filepath.Join(skillsDir, "readme.notes"))
	if string(gotNotes) != skillNotes {
		t.Fatalf("non-JS file altered: %q", string(gotNotes))
	}

	// Strict idempotency: set explicit past mtimes on every file in slotDir,
	// re-run applyV8 + verifyV8, and assert zero files were rewritten (identical bytes & mtimes)!
	past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	mtimesBefore := map[string]time.Time{}
	contentsBefore := map[string][]byte{}
	if err := filepath.Walk(slotDir, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil || info.IsDir() {
			return walkErr
		}
		if err := os.Chtimes(p, past, past); err != nil {
			return err
		}
		st, err := os.Stat(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(slotDir, p)
		mtimesBefore[rel] = st.ModTime()
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		contentsBefore[rel] = b
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := applyV8(slotDir); err != nil {
		t.Fatalf("second applyV8 failed: %v", err)
	}
	if err := verifyV8(slotDir); err != nil {
		t.Fatalf("second verifyV8 failed: %v", err)
	}

	for rel, beforeTime := range mtimesBefore {
		full := filepath.Join(slotDir, rel)
		st, err := os.Stat(full)
		if err != nil {
			t.Fatalf("stat %s after second run: %v", rel, err)
		}
		if !st.ModTime().Equal(beforeTime) {
			t.Fatalf("idempotent re-run rewrote %s (mtime %v -> %v)", rel, beforeTime, st.ModTime())
		}
		after, _ := os.ReadFile(full)
		if !bytes.Equal(after, contentsBefore[rel]) {
			t.Fatalf("idempotent re-run changed bytes of %s", rel)
		}
	}
}

func TestV8HardlinkSafetyAcrossSiblingSlots(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	slotA := filepath.Join(root, "slotA")
	slotB := filepath.Join(root, "slotB")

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
					provider.ToolCallBlock{ID: "t1", Name: "search_web", Arguments: json.RawMessage(`{"query":"cold","count":4}`)},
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
					provider.ToolCallBlock{ID: "t2", Name: "search_web", Arguments: json.RawMessage(`{"query":"warm","count":6}`)},
				},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := storeA.WriteMeta("s1", []byte(`{"id":"s1","sessionGrants":[{"id":"g1","effect":"allow","kind":"tool","pattern":"search_web"}]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := storeA.AgeSession(context.Background(), "s1", sessionstore.AgePolicy{HotKeepTurns: 1, WarmMaxAge: time.Hour, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slotA, "sessions", "flat.jsonl"), []byte(`{"v":1,"kind":"turn","turn":1,"messages":[{"role":"assistant","content":[{"id":"f1","name":"search_web","arguments":{"query":"q","count":3}}]}]}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slotA, "sessions", "flat.wal.jsonl"), []byte(`{"v":1,"type":"session_grants","sessionGrants":[{"id":"wg","effect":"allow","kind":"tool","pattern":"search_web"}]}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slotA, "config.json"), []byte(`{"settings":{"permission_rules":[{"id":"r1","effect":"allow","kind":"tool","pattern":"search_web"}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(slotA, "skills"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slotA, "skills", "custom.js"), []byte(`export default { name: "custom", description: "d", permissions: { search_web: "yolo" }, body: "b" };`), 0o600); err != nil {
		t.Fatal(err)
	}

	hardlinkTree(t, slotA, slotB)
	snapBefore := snapshotTree(t, slotA)

	if err := applyV8(slotB); err != nil {
		t.Fatalf("applyV8(slotB): %v", err)
	}
	if err := verifyV8(slotB); err != nil {
		t.Fatalf("verifyV8(slotB): %v", err)
	}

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

func TestVerifyV8RejectsUnmigratedSearchWebInEverySurface(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		setup func(slotDir string)
	}{
		{
			name: "v2 warm segment tool call",
			setup: func(slotDir string) {
				st := sessionstore.New(slotDir)
				_, _ = st.AppendTurns("s1", []sessionstore.TurnWrite{{
					TurnSeq:       1,
					CreatedAtUnix: time.Now().Unix(),
					Messages: []provider.Message{{
						ID:   "m1",
						Role: provider.RoleAssistant,
						Content: []provider.Content{
							provider.ToolCallBlock{ID: "tc1", Name: "search_web", Arguments: json.RawMessage(`{"query":"q"}`)},
						},
					}},
				}})
				_ = st.WriteMeta("s1", []byte(`{"id":"s1"}`))
			},
		},
		{
			name: "v2 cold segment tool call",
			setup: func(slotDir string) {
				st := sessionstore.New(slotDir, sessionstore.WithWarmSegmentLimits(8*1024*1024, 1))
				_, _ = st.AppendTurns("s1", []sessionstore.TurnWrite{
					{
						TurnSeq:       1,
						CreatedAtUnix: time.Now().Add(-72 * time.Hour).Unix(),
						Messages: []provider.Message{{
							ID:   "m1",
							Role: provider.RoleAssistant,
							Content: []provider.Content{
								provider.ToolCallBlock{ID: "tc1", Name: "search_web", Arguments: json.RawMessage(`{"query":"q"}`)},
							},
						}},
					},
					{
						TurnSeq:       2,
						CreatedAtUnix: time.Now().Unix(),
						Messages:      []provider.Message{{ID: "m2", Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "hi"}}}},
					},
				})
				_ = st.WriteMeta("s1", []byte(`{"id":"s1"}`))
				_, _ = st.AgeSession(context.Background(), "s1", sessionstore.AgePolicy{HotKeepTurns: 1, WarmMaxAge: time.Hour, Now: time.Now()})
			},
		},
		{
			name: "v2 meta sessionGrants",
			setup: func(slotDir string) {
				st := sessionstore.New(slotDir)
				_ = st.WriteMeta("s1", []byte(`{"id":"s1","sessionGrants":[{"effect":"allow","kind":"tool","pattern":"search_web"}]}`))
			},
		},
		{
			name: "v2 meta session_grants",
			setup: func(slotDir string) {
				st := sessionstore.New(slotDir)
				_ = st.WriteMeta("s1", []byte(`{"id":"s1","session_grants":[{"effect":"deny","kind":"tool","pattern":"SEARCH_WEB"}]}`))
			},
		},
		{
			name: "v2 session dir WAL msg",
			setup: func(slotDir string) {
				dir := filepath.Join(slotDir, "sessions", "s1")
				_ = os.MkdirAll(dir, 0o700)
				_ = os.WriteFile(filepath.Join(dir, "turn.wal.jsonl"), []byte(`{"v":1,"type":"msg","msg":{"role":"assistant","content":[{"id":"w1","name":"search_web","arguments":{"query":"q"}}]}}`+"\n"), 0o600)
			},
		},
		{
			name: "root WAL session_grants",
			setup: func(slotDir string) {
				dir := filepath.Join(slotDir, "sessions")
				_ = os.MkdirAll(dir, 0o700)
				_ = os.WriteFile(filepath.Join(dir, "s1.wal.jsonl"), []byte(`{"v":1,"type":"session_grants","sessionGrants":[{"effect":"allow","kind":"tool","pattern":"search_web"}]}`+"\n"), 0o600)
			},
		},
		{
			name: "flat JSONL turn tool call",
			setup: func(slotDir string) {
				dir := filepath.Join(slotDir, "sessions")
				_ = os.MkdirAll(dir, 0o700)
				_ = os.WriteFile(filepath.Join(dir, "s1.jsonl"), []byte(`{"v":1,"kind":"turn","turn":1,"messages":[{"role":"assistant","content":[{"id":"f1","name":"search_web","arguments":{"query":"q"}}]}]}`+"\n"), 0o600)
			},
		},
		{
			name: "flat JSONL meta sessionGrants",
			setup: func(slotDir string) {
				dir := filepath.Join(slotDir, "sessions")
				_ = os.MkdirAll(dir, 0o700)
				_ = os.WriteFile(filepath.Join(dir, "s1.jsonl"), []byte(`{"v":1,"kind":"meta","id":"s1","sessionGrants":[{"effect":"allow","kind":"tool","pattern":"search_web"}]}`+"\n"), 0o600)
			},
		},
		{
			name: "config.json permission_rules",
			setup: func(slotDir string) {
				_ = os.WriteFile(filepath.Join(slotDir, "config.json"), []byte(`{"settings":{"permission_rules":[{"effect":"allow","kind":"tool","pattern":"search_web"}]}}`), 0o600)
			},
		},
		{
			name: "config.json permissionRules",
			setup: func(slotDir string) {
				_ = os.WriteFile(filepath.Join(slotDir, "config.json"), []byte(`{"settings":{"permissionRules":[{"effect":"allow","kind":"tool","pattern":"Search_Web"}]}}`), 0o600)
			},
		},
		{
			name: "skills bare key",
			setup: func(slotDir string) {
				_ = os.MkdirAll(filepath.Join(slotDir, "skills"), 0o700)
				_ = os.WriteFile(filepath.Join(slotDir, "skills", "s.js"), []byte(`export default { name: "s", description: "d", permissions: { search_web: "ask" }, body: "b" };`), 0o600)
			},
		},
		{
			name: "skills double-quoted key",
			setup: func(slotDir string) {
				_ = os.MkdirAll(filepath.Join(slotDir, "skills"), 0o700)
				_ = os.WriteFile(filepath.Join(slotDir, "skills", "s.js"), []byte(`export default { name: "s", description: "d", permissions: { "search_web": "ask" }, body: "b" };`), 0o600)
			},
		},
		{
			name: "skills single-quoted key",
			setup: func(slotDir string) {
				_ = os.MkdirAll(filepath.Join(slotDir, "skills"), 0o700)
				_ = os.WriteFile(filepath.Join(slotDir, "skills", "s.js"), []byte(`export default { name: "s", description: "d", permissions: { 'search_web': "ask" }, body: "b" };`), 0o600)
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			slotDir := t.TempDir()
			tc.setup(slotDir)
			if err := verifyV8(slotDir); err == nil {
				t.Fatalf("%s: verifyV8 must reject unmigrated search_web", tc.name)
			}
			// Applying v8 must clean it up so verifyV8 then passes!
			if err := applyV8(slotDir); err != nil {
				t.Fatalf("%s: applyV8 failed: %v", tc.name, err)
			}
			if err := verifyV8(slotDir); err != nil {
				t.Fatalf("%s: verifyV8 still failed after applyV8: %v", tc.name, err)
			}
		})
	}
}

func TestScanV8SkillSourceEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("parenthesized ternary inside permissions is not corrupted", func(t *testing.T) {
		t.Parallel()
		src := `const cond = true;
const alt = false;
const search_web = "ask";
export default {
  name: "ternary_perm",
  description: "Parenthesized ternary expressions inside permissions",
  permissions: {
    fetch_url: (cond ? search_web : "deny"),
    read: (alt ? "search_web" : "deny"),
    write: (cond) ? search_web : "deny",
    edit: [cond ? search_web : "deny"][0],
    web_search: "yolo",
  },
  body: "ok",
};
`
		got, hasLegacy := scanV8SkillSource(src)
		if hasLegacy {
			t.Fatalf("expected hasLegacy=false for parenthesized ternaries inside permissions, got rewritten:\n%s", got)
		}
		if got != src {
			t.Fatalf("source was unexpectedly altered:\nwant:\n%s\ngot:\n%s", src, got)
		}

		// With an actual legacy sibling key in the same permissions object, ONLY the
		// real `search_web:` property key is rewritten while every ternary stays intact.
		withReal := strings.Replace(src, `web_search: "yolo",`, `search_web: "yolo",`, 1)
		rewritten, hadLegacy := scanV8SkillSource(withReal)
		if !hadLegacy {
			t.Fatalf("expected hadLegacy=true when real search_web key is present")
		}
		if rewritten != src {
			t.Fatalf("only the real search_web key should change:\nwant:\n%s\ngot:\n%s", src, rewritten)
		}
		if hasV8LegacySkillPermission(rewritten) {
			t.Fatalf("rewritten source still flagged as legacy:\n%s", rewritten)
		}
		sk, err := skills.Parse("ternary_perm.js", []byte(rewritten))
		if err != nil {
			t.Fatalf("skills.Parse failed: %v\n%s", err, rewritten)
		}
		if sk.Permissions["web_search"].Policy != skills.PolicyYolo || sk.Permissions["fetch_url"].Policy != skills.PolicyAsk {
			t.Fatalf("unexpected parsed permissions: %+v", sk.Permissions)
		}
	})

	t.Run("parenthesized permissions object literal is migrated", func(t *testing.T) {
		t.Parallel()
		src := `const cond = false;
const search_web = "ask";
export default {
  name: "grouped_perm",
  description: "Grouped permissions object",
  permissions: ({
    search_web: "yolo",
    fetch_url: (cond ? search_web : "deny"),
  }),
  body: "ok",
};
`
		rewritten, hasLegacy := scanV8SkillSource(src)
		if !hasLegacy {
			t.Fatalf("expected hasLegacy=true for permissions: ({ search_web: \"yolo\" })")
		}
		if !strings.Contains(rewritten, `web_search: "yolo",`) {
			t.Fatalf("expected search_web key to be rewritten to web_search:\n%s", rewritten)
		}
		if !strings.Contains(rewritten, `fetch_url: (cond ? search_web : "deny"),`) {
			t.Fatalf("nested ternary inside grouped permissions was corrupted:\n%s", rewritten)
		}
		if hasV8LegacySkillPermission(rewritten) {
			t.Fatalf("rewritten grouped permissions still flagged as legacy:\n%s", rewritten)
		}
		sk, err := skills.Parse("grouped_perm.js", []byte(rewritten))
		if err != nil {
			t.Fatalf("skills.Parse failed: %v\n%s", err, rewritten)
		}
		if sk.Permissions["web_search"].Policy != skills.PolicyYolo {
			t.Fatalf("permissions = %+v, want web_search: yolo", sk.Permissions)
		}

		// Nested grouping parens with an intervening comment also work.
		nested := `export default { name: "nested_group", description: "d", permissions: (/* wrap */ ({ "search_web": "ask" })), body: "b" };`
		nestedOut, nestedLegacy := scanV8SkillSource(nested)
		if !nestedLegacy || !strings.Contains(nestedOut, `"web_search": "ask"`) {
			t.Fatalf("nested grouped permissions not rewritten (legacy=%v):\n%s", nestedLegacy, nestedOut)
		}
		if hasV8LegacySkillPermission(nestedOut) {
			t.Fatalf("rewritten nested grouped permissions still flagged as legacy:\n%s", nestedOut)
		}
	})

	t.Run("closing brace inside comment in template interpolation does not expose prose", func(t *testing.T) {
		t.Parallel()
		lineCommentSrc := "const label = \"ok\";\nexport default {\n" +
			"  name: \"tpl_line_comment\",\n" +
			"  description: \"d\",\n" +
			"  body: `${\n    label // } `\n  }\n  permissions: { search_web: \"yolo\" }`,\n" +
			"  permissions: {\n    web_search: \"ask\",\n  },\n" +
			"};\n"
		gotLine, hasLineLegacy := scanV8SkillSource(lineCommentSrc)
		if hasLineLegacy || gotLine != lineCommentSrc {
			t.Fatalf("line comment with `}` inside ${...} exposed template prose (legacy=%v):\n%s", hasLineLegacy, gotLine)
		}

		blockCommentSrc := "const label = \"ok\";\nexport default {\n" +
			"  name: \"tpl_block_comment\",\n" +
			"  description: \"d\",\n" +
			"  body: `${label /* } ` */} permissions: { search_web: \"yolo\" }\n${/* } */ `inner`} permissions: { search_web: \"yolo\" }`,\n" +
			"  permissions: {\n    search_web: \"ask\",\n  },\n" +
			"};\n"
		gotBlock, hasBlockLegacy := scanV8SkillSource(blockCommentSrc)
		if !hasBlockLegacy {
			t.Fatalf("expected real permissions.search_web after template to be detected")
		}
		if strings.Count(gotBlock, `permissions: { search_web: "yolo" }`) != 2 {
			t.Fatalf("template prose was corrupted:\n%s", gotBlock)
		}
		if !strings.Contains(gotBlock, "  permissions: {\n    web_search: \"ask\",\n  },") {
			t.Fatalf("real permissions.search_web was not rewritten:\n%s", gotBlock)
		}
		if hasV8LegacySkillPermission(gotBlock) {
			t.Fatalf("rewritten template comment skill still flagged as legacy:\n%s", gotBlock)
		}
		sk, err := skills.Parse("tpl_block_comment.js", []byte(gotBlock))
		if err != nil {
			t.Fatalf("skills.Parse failed: %v\n%s", err, gotBlock)
		}
		if sk.Permissions["web_search"].Policy != skills.PolicyAsk {
			t.Fatalf("permissions = %+v, want web_search: ask", sk.Permissions)
		}
	})
}
