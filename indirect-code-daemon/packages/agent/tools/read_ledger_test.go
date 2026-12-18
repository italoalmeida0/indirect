package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

func readResultText(t *testing.T, res core.ToolResult) string {
	t.Helper()
	var parts []string
	for _, c := range res.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			parts = append(parts, tb.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func readResultHasAttr(res core.ToolResult, key, val string) bool {
	for _, a := range res.Attrs {
		if a.Key == key && a.Value == val {
			return true
		}
	}
	return false
}

func TestReadLedgerSuppressionRetryAndRangeMerging(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	var sb strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&sb, "line-%02d content here\n", i)
	}
	content := sb.String()
	filePath := filepath.Join(dir, "sample.go")
	if err := os.WriteFile(filePath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	short12 := hex.EncodeToString(sum[:6])

	ft := NewFileTracker()
	rt := &ReadTool{CWD: dir, Sandbox: NewSandbox(dir), FileTracker: ft}

	// 1. Read lines 1-10 -> full content.
	r1, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "sample.go", "offset": 1, "limit": 10}), nil)
	if err != nil {
		t.Fatalf("read 1-10 failed: %v", err)
	}
	t1 := readResultText(t, r1)
	if !strings.Contains(t1, "line-01 content here") || !strings.Contains(t1, "line-10 content here") {
		t.Fatalf("expected lines 1-10, got:\n%s", t1)
	}
	if readResultHasAttr(r1, "dedup_suppressed", "true") {
		t.Fatal("first read must not be suppressed")
	}

	// 2. Adjacent read lines 11-20 -> full content AND merges interval to [1, 20].
	r2, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "sample.go", "offset": 11, "limit": 10}), nil)
	if err != nil {
		t.Fatalf("read 11-20 failed: %v", err)
	}
	if readResultHasAttr(r2, "dedup_suppressed", "true") || !strings.Contains(readResultText(t, r2), "line-11 content here") {
		t.Fatalf("expected adjacent range 11-20 to serve content, got:\n%s", readResultText(t, r2))
	}

	// 3. Subset read spanning merged boundary (lines 5-15) -> suppressed with 2-line notice.
	r3, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "sample.go", "offset": 5, "limit": 11}), nil)
	if err != nil {
		t.Fatalf("read 5-15 failed: %v", err)
	}
	t3 := readResultText(t, r3)
	wantNotice := fmt.Sprintf("Already read sample.go lines 5-15 (unchanged, sha256=%s).\nRepeat the same read call once more if you need the content re-shown.", short12)
	if t3 != wantNotice {
		t.Fatalf("unexpected suppression notice:\ngot:  %q\nwant: %q", t3, wantNotice)
	}
	if !readResultHasAttr(r3, "dedup_suppressed", "true") {
		t.Fatal("expected dedup_suppressed=true attr on suppressed read")
	}

	// 4. Repeat the exact same read (5-15) once more -> 1-shot retry escape hatch serves full content!
	r4, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "sample.go", "offset": 5, "limit": 11}), nil)
	if err != nil {
		t.Fatalf("retry read 5-15 failed: %v", err)
	}
	t4 := readResultText(t, r4)
	if readResultHasAttr(r4, "dedup_suppressed", "true") || !strings.Contains(t4, "line-05 content here") || !strings.Contains(t4, "line-15 content here") {
		t.Fatalf("1-shot retry escape hatch should serve full content, got:\n%s", t4)
	}

	// 5. Third identical read (5-15) -> override was consumed, suppressed again!
	r5, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "sample.go", "offset": 5, "limit": 11}), nil)
	if err != nil {
		t.Fatalf("third read 5-15 failed: %v", err)
	}
	if !readResultHasAttr(r5, "dedup_suppressed", "true") || !strings.Contains(readResultText(t, r5), "Already read sample.go lines 5-15") {
		t.Fatalf("expected suppression after 1-shot override consumed, got:\n%s", readResultText(t, r5))
	}

	// 6. Uncovered tail (lines 18-30) -> serves full content (21-30 wasn't covered) and merges to [1, 30].
	r6, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "sample.go", "offset": 18, "limit": 13}), nil)
	if err != nil {
		t.Fatalf("read 18-30 failed: %v", err)
	}
	if readResultHasAttr(r6, "dedup_suppressed", "true") || !strings.Contains(readResultText(t, r6), "line-30 content here") {
		t.Fatalf("uncovered tail read should return content, got:\n%s", readResultText(t, r6))
	}

	// 7. Whole-file read (no offset/limit -> 1-30) is now fully covered -> suppressed!
	r7, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "sample.go"}), nil)
	if err != nil {
		t.Fatalf("full read failed: %v", err)
	}
	if !readResultHasAttr(r7, "dedup_suppressed", "true") || !strings.Contains(readResultText(t, r7), "Already read sample.go lines 1-30") {
		t.Fatalf("expected full file read to be suppressed after [1,30] covered, got:\n%s", readResultText(t, r7))
	}
}

func TestReadLedgerExternalChangeAlertAndEditWriteInvalidation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "app.go")
	if err := os.WriteFile(filePath, []byte("package app\nconst v = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sb := NewSandbox(dir)
	ft := NewFileTracker()
	rt := &ReadTool{CWD: dir, Sandbox: sb, FileTracker: ft}
	et := &EditTool{CWD: dir, Sandbox: sb, FileTracker: ft}
	wt := &WriteTool{CWD: dir, Sandbox: sb, FileTracker: ft}

	// Initial read records sha256 + [1, 2].
	if _, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "app.go"}), nil); err != nil {
		t.Fatal(err)
	}

	// External modification on disk (outside edit/write).
	if err := os.WriteFile(filePath, []byte("package app\nconst v = 2\nconst extra = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resChanged, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "app.go"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	txtChanged := readResultText(t, resChanged)
	if !strings.HasPrefix(txtChanged, "[Note: file changed on disk since last read]\n") {
		t.Fatalf("expected external change note prefix, got:\n%s", txtChanged)
	}
	if !strings.Contains(txtChanged, "const v = 2") || !strings.Contains(txtChanged, "const extra = true") {
		t.Fatalf("expected fresh file content after external change, got:\n%s", txtChanged)
	}

	// Immediate second read with new unchanged sha256 is suppressed.
	resSupp, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "app.go"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !readResultHasAttr(resSupp, "dedup_suppressed", "true") {
		t.Fatalf("expected suppression on unchanged post-change file, got:\n%s", readResultText(t, resSupp))
	}

	// EditTool invalidates ReadLedger without triggering external-change note AND without breaking overwrite guard.
	if _, err := et.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":     "app.go",
		"old_text": "const v = 2",
		"new_text": "const v = 3",
	}), nil); err != nil {
		t.Fatalf("edit failed: %v", err)
	}
	if !ft.WasRead(filePath) || !ft.WasTouched(filePath) {
		t.Fatal("edit invalidation must keep unread-overwrite-guard tracking intact")
	}
	resAfterEdit, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "app.go"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	txtAfterEdit := readResultText(t, resAfterEdit)
	if readResultHasAttr(resAfterEdit, "dedup_suppressed", "true") {
		t.Fatal("read after edit must not be suppressed")
	}
	if strings.Contains(txtAfterEdit, "[Note: file changed on disk since last read]") {
		t.Fatalf("read after own edit must not emit external-change note:\n%s", txtAfterEdit)
	}
	if !strings.Contains(txtAfterEdit, "const v = 3") {
		t.Fatalf("expected edited content, got:\n%s", txtAfterEdit)
	}

	// WriteTool also invalidates ReadLedger cleanly and still permits overwrite (no overwrite:true needed).
	if _, err := wt.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":    "app.go",
		"content": "package app\nconst v = 4\n",
	}), nil); err != nil {
		t.Fatalf("write after read failed: %v", err)
	}
	resAfterWrite, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "app.go"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if readResultHasAttr(resAfterWrite, "dedup_suppressed", "true") ||
		strings.Contains(readResultText(t, resAfterWrite), "[Note: file changed on disk since last read]") ||
		!strings.Contains(readResultText(t, resAfterWrite), "const v = 4") {
		t.Fatalf("unexpected read after write:\n%s", readResultText(t, resAfterWrite))
	}

	// ResetReadLedger (compaction / ViewLatch advance) clears covered ranges while keeping overwrite guard!
	ft.ResetReadLedger()
	if !ft.WasRead(filePath) || !ft.WasTouched(filePath) {
		t.Fatal("ResetReadLedger must preserve unread-overwrite-guard read/written tracking")
	}
	resAfterReset, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "app.go"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if readResultHasAttr(resAfterReset, "dedup_suppressed", "true") || !strings.Contains(readResultText(t, resAfterReset), "const v = 4") {
		t.Fatalf("read after ResetReadLedger must return full content, got:\n%s", readResultText(t, resAfterReset))
	}
}

func TestReadLedgerSkipsImagesPDFsAndPTCReads(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ft := NewFileTracker()
	rt := &ReadTool{CWD: dir, Sandbox: NewSandbox(dir), FileTracker: ft}

	// Image file must NEVER be suppressed across repeated reads.
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	img.SetRGBA(0, 0, color.RGBA{R: 200, G: 50, B: 50, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "icon.png"), pngBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		res, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "icon.png"}), nil)
		if err != nil {
			t.Fatalf("image read %d failed: %v", i+1, err)
		}
		if readResultHasAttr(res, "dedup_suppressed", "true") {
			t.Fatalf("image read %d must never be suppressed", i+1)
		}
	}

	// Text file read via PTC context (withSkipReadLedger) must neither populate
	// nor be suppressed by ReadLedger.
	txtPath := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(txtPath, []byte("alpha\nbeta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ptcRes1, err := rt.Execute(withSkipReadLedger(context.Background()), mustJSON(t, map[string]any{"path": "notes.txt"}), nil)
	if err != nil || readResultHasAttr(ptcRes1, "dedup_suppressed", "true") || !strings.Contains(readResultText(t, ptcRes1), "alpha") {
		t.Fatalf("PTC read 1 unexpected: err=%v text=%q", err, readResultText(t, ptcRes1))
	}
	// Model read right after PTC read still returns full content (PTC didn't show it to model).
	modelRes1, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "notes.txt"}), nil)
	if err != nil || readResultHasAttr(modelRes1, "dedup_suppressed", "true") || !strings.Contains(readResultText(t, modelRes1), "alpha") {
		t.Fatalf("model read after PTC read must not be suppressed: err=%v text=%q", err, readResultText(t, modelRes1))
	}
	// Subsequent PTC read still gets raw file content even though model already read it!
	ptcRes2, err := rt.Execute(withSkipReadLedger(context.Background()), mustJSON(t, map[string]any{"path": "notes.txt"}), nil)
	if err != nil || readResultHasAttr(ptcRes2, "dedup_suppressed", "true") || !strings.Contains(readResultText(t, ptcRes2), "alpha") {
		t.Fatalf("PTC read after model read must not be suppressed: err=%v text=%q", err, readResultText(t, ptcRes2))
	}
}

func TestReadLedgerConcurrentWavesRaceFree(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	var sb strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&sb, "row-%03d\n", i)
	}
	p := filepath.Join(dir, "concurrent.txt")
	if err := os.WriteFile(p, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	ft := NewFileTracker()
	rt := &ReadTool{CWD: dir, Sandbox: NewSandbox(dir), FileTracker: ft}

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers*4)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := 0; iter < 4; iter++ {
				offset := (id%4)*10 + 1
				raw := mustJSON(t, map[string]any{"path": "concurrent.txt", "offset": offset, "limit": 15})
				if _, err := rt.Execute(context.Background(), raw, nil); err != nil {
					errs <- err
					return
				}
				if id%5 == 0 && iter == 2 {
					_ = ft.SnapshotReadLedger()
				}
				if id%7 == 0 && iter == 3 {
					ft.ResetReadLedger()
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent read failed: %v", err)
	}
	if !ft.WasRead(p) {
		t.Fatal("expected FileTracker.WasRead to stay true across concurrent waves and resets")
	}
}
