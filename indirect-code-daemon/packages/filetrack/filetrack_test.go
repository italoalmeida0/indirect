package filetrack

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFirstSightingWins(t *testing.T) {
	t.Parallel()
	tr := NewTurnTracker()
	tr.NoteRead("/a.txt", "v1")
	tr.NoteRead("/a.txt", "v2")
	tr.NoteEditBefore("/a.txt", "v3")
	tr.NoteWrite("/a.txt", true, "v4")
	snap := tr.Snapshot()
	if len(snap) != 1 || snap[0].Before != "v1" {
		t.Fatalf("first sighting must win: %+v", snap)
	}
}

func TestWriteNewThenBuild(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tr := NewTurnTracker()
	p := filepath.Join(dir, "new.txt")
	tr.NoteWrite(p, false, "")
	if err := os.WriteFile(p, []byte("hello\nworld\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	changed := BuildChanged(tr.Snapshot(), dir)
	if len(changed) != 1 || changed[0].Status != "new" {
		t.Fatalf("want one new file: %+v", changed)
	}
	if !strings.Contains(changed[0].Diff, "+hello") || !strings.Contains(changed[0].Diff, "+world") {
		t.Fatalf("new diff must list added lines:\n%s", changed[0].Diff)
	}
	if changed[0].Additions != 2 {
		t.Fatalf("additions = %d, want 2", changed[0].Additions)
	}
}

func TestWriteNewThenDeletedIsIgnored(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tr := NewTurnTracker()
	p := filepath.Join(dir, "tmp.txt")
	tr.NoteWrite(p, false, "")
	// File never materialized on disk: created and deleted within the turn.
	changed := BuildChanged(tr.Snapshot(), dir)
	if len(changed) != 0 {
		t.Fatalf("created-then-deleted must be ignored: %+v", changed)
	}
}

func TestModifiedAndDeleted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mod := writeFile(t, dir, "mod.txt", "a\nb\nc\n")
	del := writeFile(t, dir, "del.txt", "x\ny\n")
	tr := NewTurnTracker()
	tr.NoteEditBefore(mod, "a\nb\nc\n")
	tr.NoteRead(del, "x\ny\n")
	if err := os.WriteFile(mod, []byte("a\nB\nc\nd\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(del); err != nil {
		t.Fatal(err)
	}
	changed := BuildChanged(tr.Snapshot(), dir)
	if len(changed) != 2 {
		t.Fatalf("want modified+deleted: %+v", changed)
	}
	var m, d *ChangedFile
	for i := range changed {
		if changed[i].Status == "modified" {
			m = &changed[i]
		}
		if changed[i].Status == "deleted" {
			d = &changed[i]
		}
	}
	if m == nil || d == nil {
		t.Fatalf("missing entries: %+v", changed)
	}
	if !strings.Contains(m.Diff, "-b") || !strings.Contains(m.Diff, "+B") || !strings.Contains(m.Diff, "+d") {
		t.Fatalf("modified diff wrong:\n%s", m.Diff)
	}
	if !strings.Contains(d.Diff, "-x") {
		t.Fatalf("deleted diff wrong:\n%s", d.Diff)
	}
	if m.Rel != "mod.txt" || d.Rel != "del.txt" {
		t.Fatalf("rel paths wrong: %q %q", m.Rel, d.Rel)
	}
}

func TestReadOnlyIsNotChanged(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := writeFile(t, dir, "same.txt", "same\n")
	tr := NewTurnTracker()
	tr.NoteRead(p, "same\n")
	if changed := BuildChanged(tr.Snapshot(), dir); len(changed) != 0 {
		t.Fatalf("merely read files must not appear: %+v", changed)
	}
}

func TestLegacyBalloonJSONIgnoresRemovedUndoFields(t *testing.T) {
	t.Parallel()
	raw := `{"turn_index":2,"at":100,"message_index":4,"files":[{"path":"/w/a.ts","rel":"a.ts","status":"modified","diff":"@@ -1 +1 @@\n-old\n+new\n","additions":1,"deletions":1,"before":"old\n","after":"new\n","reverse_patch":"@@ -1 +1 @@\n","undone":true}]}`
	var tc TurnChanges
	if err := json.Unmarshal([]byte(raw), &tc); err != nil {
		t.Fatalf("unmarshal legacy TurnChanges failed: %v", err)
	}
	if tc.TurnIndex != 2 || tc.MessageIndex != 4 || len(tc.Files) != 1 {
		t.Fatalf("unexpected TurnChanges: %+v", tc)
	}
	f := tc.Files[0]
	if f.Rel != "a.ts" || f.Status != "modified" || f.Additions != 1 || f.Deletions != 1 || !strings.Contains(f.Diff, "+new") {
		t.Fatalf("unexpected ChangedFile: %+v", f)
	}
}

func TestUnifiedDiffSingleLineChangeIsLineOriented(t *testing.T) {
	t.Parallel()
	before := "import { displayToolArgs, withoutTodoActivity } from \"./live\";\n"
	after := "import { displayToolArgs, withoutContinueNudges, withoutTodoActivity } from \"./live\";\n"
	diff, adds, dels := UnifiedDiff("transcript.ts", before, after)
	if adds != 1 || dels != 1 {
		t.Fatalf("adds=%d dels=%d, want 1/1:\n%s", adds, dels, diff)
	}
	if !strings.Contains(diff, "-"+strings.TrimSuffix(before, "\n")+"\n") {
		t.Fatalf("missing full old line as del row:\n%s", diff)
	}
	if !strings.Contains(diff, "+"+strings.TrimSuffix(after, "\n")+"\n") {
		t.Fatalf("missing full new line as add row:\n%s", diff)
	}
	if strings.Contains(diff, "+ withoutContinueNudges,\n") {
		t.Fatalf("mid-line fragment rendered as its own row:\n%s", diff)
	}
	if !strings.Contains(diff, "@@ -1,1 +1,1 @@") {
		t.Fatalf("wrong hunk header for a single-line change:\n%s", diff)
	}
}

func TestUnifiedDiffCounts(t *testing.T) {
	t.Parallel()
	diff, adds, dels := UnifiedDiff("f.txt", "a\nb\nc\n", "a\nB\nc\nd\n")
	if adds != 2 || dels != 1 {
		t.Fatalf("adds=%d dels=%d, want 2/1:\n%s", adds, dels, diff)
	}
	if !strings.Contains(diff, "@@ ") || !strings.Contains(diff, "--- f.txt") {
		t.Fatalf("missing unified headers:\n%s", diff)
	}
}
