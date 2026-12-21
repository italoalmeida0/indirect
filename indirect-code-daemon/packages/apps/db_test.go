package apps

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAppDB_CRUD_Find_Search_Batch_Cache_Persistence(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	db, err := OpenAppDB(dir)
	if err != nil {
		t.Fatalf("OpenAppDB: %v", err)
	}

	// Fake clock for deterministic TTL cache test.
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	db.now = func() time.Time { return now }

	// KV CRUD + List.
	if err := db.Set("pref:theme", "dark"); err != nil {
		t.Fatal(err)
	}
	if err := db.Set("pref:lang", "en"); err != nil {
		t.Fatal(err)
	}
	if err := db.Set("other:count", 42); err != nil {
		t.Fatal(err)
	}
	if v, ok := db.Get("pref:theme"); !ok || v != "dark" {
		t.Fatalf("Get pref:theme = (%v, %v)", v, ok)
	}
	prefs := db.List("pref:", 0)
	if len(prefs) != 2 || prefs[0].Key != "pref:lang" || prefs[1].Key != "pref:theme" {
		t.Fatalf("unexpected List(pref:): %#v", prefs)
	}
	if err := db.Del("pref:lang"); err != nil {
		t.Fatal(err)
	}
	if _, ok := db.Get("pref:lang"); ok {
		t.Fatalf("expected deleted key to be absent")
	}

	// Collections CRUD + auto ID + duplicate rejection.
	tasks := db.Collection("tasks")
	inserted, err := tasks.Insert(map[string]any{"title": "Build quickjs runtime", "priority": 2, "status": "open", "tags": []any{"go", "qjs"}})
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	autoID, _ := inserted["id"].(string)
	if autoID == "" {
		t.Fatalf("expected auto-generated id")
	}
	if _, err := tasks.Put("t1", map[string]any{"title": "Design Apple SVG icons", "priority": 3, "status": "open", "meta": map[string]any{"owner": "alice"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Put("t2", map[string]any{"title": "Ship release artifact", "priority": 1, "status": "done", "meta": map[string]any{"owner": "bob"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Insert(map[string]any{"id": "t1", "title": "dup"}); err == nil {
		t.Fatalf("expected duplicate Insert to fail")
	}

	updated, err := tasks.Update("t1", map[string]any{"status": "in-progress"})
	if err != nil {
		t.Fatal(err)
	}
	if updated["status"] != "in-progress" || updated["title"] != "Design Apple SVG icons" {
		t.Fatalf("unexpected updated doc: %#v", updated)
	}

	// Find with operators, nested dot-path, sort, limit/offset.
	openOrHigh, err := tasks.Find(map[string]any{"priority": map[string]any{"$gte": 2}}, "priority", true, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(openOrHigh) != 2 || openOrHigh[0]["id"] != "t1" || openOrHigh[1]["id"] != autoID {
		t.Fatalf("unexpected sorted Find: %#v", openOrHigh)
	}
	byOwner, err := tasks.Find(map[string]any{"meta.owner": "alice"}, "", false, 0, 0)
	if err != nil || len(byOwner) != 1 || byOwner[0]["id"] != "t1" {
		t.Fatalf("unexpected nested path Find: %#v (err=%v)", byOwner, err)
	}
	if n := tasks.Count(map[string]any{"status": "done"}); n != 1 {
		t.Fatalf("Count(done) = %d, want 1", n)
	}

	// Search: exact, substring, and fuzzy typo tolerance ("quikjs" -> "quickjs").
	hits := tasks.Search("quikjs runtime", []string{"title"}, 5)
	if len(hits) == 0 || hits[0]["id"] != autoID {
		t.Fatalf("expected fuzzy search to match quickjs doc, got %#v", hits)
	}
	svgHits := tasks.Search("apple icon", nil, 5)
	if len(svgHits) == 0 || svgHits[0]["id"] != "t1" {
		t.Fatalf("expected search to match Apple SVG doc, got %#v", svgHits)
	}

	// Atomic Batch: failed batch leaves state untouched; valid batch applies all.
	if err := db.Batch([]BatchOp{
		{Op: "kv.set", Key: "batch:1", Value: "should-rollback"},
		{Op: "col.update", Collection: "tasks", ID: "missing-id", Patch: map[string]any{"x": 1}},
	}); err == nil {
		t.Fatalf("expected invalid batch to fail")
	}
	if _, ok := db.Get("batch:1"); ok {
		t.Fatalf("failed batch leaked kv.set")
	}
	if err := db.Batch([]BatchOp{
		{Op: "kv.set", Key: "batch:ok", Value: true},
		{Op: "col.put", Collection: "tasks", ID: "t3", Doc: map[string]any{"title": "Batch item", "priority": 5}},
		{Op: "col.remove", Collection: "tasks", ID: "t2"},
	}); err != nil {
		t.Fatalf("valid batch failed: %v", err)
	}

	// TTL Cache.
	if err := db.CacheSet("weather", map[string]any{"temp": 22}, 60); err != nil {
		t.Fatal(err)
	}
	if v, ok := db.CacheGet("weather"); !ok || v.(map[string]any)["temp"].(float64) != 22 {
		t.Fatalf("CacheGet failed: (%#v, %v)", v, ok)
	}
	now = now.Add(61 * time.Second)
	if _, ok := db.CacheGet("weather"); ok {
		t.Fatalf("expected TTL cache entry to expire after 61s")
	}

	// Export + Close + Reopen persistence verification.
	exported, err := db.ExportJSON()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db2, err := OpenAppDB(dir)
	if err != nil {
		t.Fatalf("reopen AppDB: %v", err)
	}
	if v, ok := db2.Get("batch:ok"); !ok || v != true {
		t.Fatalf("reopened KV missing batch:ok: (%v, %v)", v, ok)
	}
	if _, ok := db2.GetDoc("tasks", "t2"); ok {
		t.Fatalf("expected t2 removed after reopen")
	}
	if doc, ok := db2.GetDoc("tasks", "t3"); !ok || doc["title"] != "Batch item" {
		t.Fatalf("reopened collection missing t3: (%#v, %v)", doc, ok)
	}
	_ = db2.Close()

	// ImportJSON into fresh DB.
	db3, err := OpenAppDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db3.Close()
	if err := db3.ImportJSON(exported); err != nil {
		t.Fatalf("ImportJSON: %v", err)
	}
	if v, ok := db3.Get("pref:theme"); !ok || v != "dark" {
		t.Fatalf("imported DB missing pref:theme")
	}
}

func TestAppDB_WALCompactionAndTornTailRecovery(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	db, err := OpenAppDB(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Exceed 200-op compaction threshold.
	for i := 0; i < 205; i++ {
		if err := db.Set("k"+string(rune('a'+i%26))+string(rune('0'+i/26)), i); err != nil {
			t.Fatalf("Set %d: %v", i, err)
		}
	}
	if ops := db.WALOps(); ops != 5 {
		t.Fatalf("expected WALOps to reset after 200-op compaction and hold 5, got %d", ops)
	}

	// Simulate an uncompacted crash with a torn trailing WAL line.
	if db.walFile != nil {
		_ = db.walFile.Close()
		db.walFile = nil
	}
	db.closed = true

	walPath := filepath.Join(dir, "db.wal.jsonl")
	f, err := os.OpenFile(walPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"op":"kv.set","key":"torn","value":`) // incomplete JSON without newline
	_ = f.Close()

	recovered, err := OpenAppDB(dir)
	if err != nil {
		t.Fatalf("OpenAppDB failed on torn WAL tail: %v", err)
	}
	defer recovered.Close()

	if _, ok := recovered.Get("torn"); ok {
		t.Fatalf("torn trailing entry should not have been applied")
	}
	if len(recovered.List("k", 0)) < 200 {
		t.Fatalf("expected >= 200 persisted keys after recovery, got %d", len(recovered.List("k", 0)))
	}
}
