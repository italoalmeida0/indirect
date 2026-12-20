package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/image/bmp"

	"indirect/indirect-code-daemon/packages/plugins"
	"indirect/indirect-code-daemon/packages/skills"
)

func TestBrowseProjectFilesConfinementSortingHiddenAndProtected(t *testing.T) {
	t.Parallel()
	baseTmp := t.TempDir()
	rootDir := filepath.Join(baseTmp, ".indirect-code")
	slotDir := filepath.Join(rootDir, "slots", "slot-a")
	ws := filepath.Join(baseTmp, "workspace")
	outsideDir := filepath.Join(baseTmp, "outside")
	for _, d := range []string{
		slotDir,
		ws,
		filepath.Join(ws, "AlphaDir", "nested"),
		filepath.Join(ws, "zeta_dir"),
		filepath.Join(ws, ".hidden_dir"),
		filepath.Join(ws, ".git", "hooks"),
		filepath.Join(ws, ".indirect"),
		outsideDir,
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	writeTestFile := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeTestFile(filepath.Join(ws, "README.md"), []byte("# Hello\n"))
	writeTestFile(filepath.Join(ws, "app.ts"), []byte("export const x = 1;\n"))
	writeTestFile(filepath.Join(ws, "notes.txt"), []byte("plain notes\n"))
	writeTestFile(filepath.Join(ws, "photo.png"), makeSolidTestPNG(t, 16, 16, color.RGBA{R: 10, G: 20, B: 30, A: 255}))
	writeTestFile(filepath.Join(ws, "doc.pdf"), buildMinimalVectorQuadrantPDF())
	writeTestFile(filepath.Join(ws, "clip.mp4"), []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p'})
	writeTestFile(filepath.Join(ws, "song.mp3"), []byte("ID3\x03\x00\x00"))
	writeTestFile(filepath.Join(ws, "raw.bin"), []byte{0x00, 0x01, 0x02, 0xFF})
	writeTestFile(filepath.Join(ws, ".env"), []byte("SECRET=1\n"))
	writeTestFile(filepath.Join(ws, ".env.example"), []byte("SECRET=changeme\n"))
	writeTestFile(filepath.Join(ws, ".gitignore"), []byte("node_modules/\n"))
	writeTestFile(filepath.Join(ws, ".hidden_file"), []byte("hidden\n"))
	writeTestFile(filepath.Join(ws, ".git", "config"), []byte("[core]\n"))
	writeTestFile(filepath.Join(ws, ".git", "hooks", "pre-commit"), []byte("#!/bin/sh\n"))
	writeTestFile(filepath.Join(ws, ".indirect", "rules.json"), []byte("{}\n"))
	writeTestFile(filepath.Join(ws, "AlphaDir", "nested", "deep.go"), []byte("package nested\n"))
	writeTestFile(filepath.Join(outsideDir, "secret.txt"), []byte("outside secret\n"))

	// Create symlinks where supported by OS/privileges.
	symlinksSupported := false
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(ws, "escape_file.txt")); err == nil {
		symlinksSupported = true
		if err := os.Symlink(outsideDir, filepath.Join(ws, "escape_dir")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(ws, "README.md"), filepath.Join(ws, "inside_link.md")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(ws, ".env"), filepath.Join(ws, "sneaky_env.txt")); err != nil {
			t.Fatal(err)
		}
	}

	// Seed projects.json with proj-1 -> ws and start projectsActor.
	projJSON, err := json.Marshal([]ProjectEntry{
		{ID: "proj-1", Name: "Workspace", Path: ws},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(filepath.Join(slotDir, "projects.json"), projJSON)

	projAct := newProjectsActor(slotDir)
	var projWg sync.WaitGroup
	projWg.Add(1)
	go projAct.run(&projWg)
	defer func() {
		projAct.control <- shutdownMsg{}
		projWg.Wait()
	}()

	// Seed session record pointing at ws, plus a purged session.
	store := newDiskStore(slotDir)
	sessionID := "sess-browse-1"
	if err := store.saveSessionSync(&SessionRecord{
		ID:      sessionID,
		CWD:     ws,
		Title:   "Browse Test",
		Status:  "idle",
		Options: SessionOptions{Mode: "agentic", Access: "auto"},
	}); err != nil {
		t.Fatal(err)
	}
	purgedID := "sess-purged-browse"
	markSessionPurged(slotDir, purgedID)

	cfgCell := &configCell{}
	cfgCell.store(&DaemonConfig{HostID: "test-host"})
	wsAct := newWSActor()
	srv := newWSServer(slotDir, cfgCell, nil, nil, projAct, nil, wsAct)
	defer srv.waitForLanes()

	callBrowse := func(req map[string]any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		srv.handleRaw(raw)
		select {
		case ev := <-wsAct.outbound:
			return ev.(map[string]any)
		default:
			t.Fatalf("expected project_files event, got none")
			return nil
		}
	}

	canonWS, err := plugins.EvalPath(ws)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Root listing via sessionId with showHidden=false.
	ev := callBrowse(map[string]any{
		"type":       "browse_project_files",
		"requestId":  "req-root",
		"sessionId":  sessionID,
		"showHidden": false,
	})
	if ev["type"] != "project_files" || ev["requestId"] != "req-root" || ev["error"] != "" {
		t.Fatalf("root browse failed: %+v", ev)
	}
	if ev["root"] != canonWS || ev["path"] != canonWS || ev["parent"] != "" || ev["relPath"] != "" {
		t.Fatalf("unexpected root metadata: root=%v path=%v parent=%v relPath=%v", ev["root"], ev["path"], ev["parent"], ev["relPath"])
	}
	if ev["rootName"] != filepath.Base(canonWS) || ev["truncated"] != false {
		t.Fatalf("unexpected rootName/truncated: %+v", ev)
	}

	entries, ok := ev["entries"].([]projectFileEntry)
	if !ok {
		t.Fatalf("expected []projectFileEntry, got %T", ev["entries"])
	}
	byName := map[string]projectFileEntry{}
	for _, e := range entries {
		byName[e.Name] = e
		if strings.HasPrefix(e.Name, ".") {
			t.Fatalf("showHidden=false leaked dot entry %q", e.Name)
		}
		if e.Name == "escape_file.txt" || e.Name == "escape_dir" {
			t.Fatalf("outside-root symlink %q must be skipped", e.Name)
		}
	}
	// Verify dirs first, case-insensitive alpha sorting.
	if len(entries) < 2 || !entries[0].IsDir || !entries[1].IsDir || entries[0].Name != "AlphaDir" || entries[1].Name != "zeta_dir" {
		t.Fatalf("expected AlphaDir then zeta_dir first, got: %+v", entries)
	}
	for i := 2; i < len(entries); i++ {
		if entries[i].IsDir {
			t.Fatalf("directory %q appeared after files", entries[i].Name)
		}
		if i > 2 && strings.ToLower(entries[i-1].Name) > strings.ToLower(entries[i].Name) {
			t.Fatalf("files not sorted case-insensitively: %q before %q", entries[i-1].Name, entries[i].Name)
		}
	}
	// Verify kind & ext classification.
	wantKinds := map[string]struct {
		kind string
		ext  string
	}{
		"AlphaDir":  {"dir", ""},
		"README.md": {"markdown", ".md"},
		"app.ts":    {"code", ".ts"},
		"notes.txt": {"text", ".txt"},
		"photo.png": {"image", ".png"},
		"doc.pdf":   {"pdf", ".pdf"},
		"clip.mp4":  {"video", ".mp4"},
		"song.mp3":  {"audio", ".mp3"},
		"raw.bin":   {"binary", ".bin"},
	}
	for name, want := range wantKinds {
		got, exists := byName[name]
		if !exists {
			t.Fatalf("missing expected entry %q", name)
		}
		if got.Kind != want.kind || got.Ext != want.ext {
			t.Fatalf("entry %q: got kind=%q ext=%q, want kind=%q ext=%q", name, got.Kind, got.Ext, want.kind, want.ext)
		}
	}
	if symlinksSupported {
		if _, ok := byName["inside_link.md"]; !ok {
			t.Fatalf("in-root symlink inside_link.md should be included")
		}
		if sneaky, ok := byName["sneaky_env.txt"]; !ok || !sneaky.Protected {
			t.Fatalf("symlink to .env must be marked protected: %+v", sneaky)
		}
	}

	// 2. showHidden=true shows dotfiles and marks protected entries.
	evHidden := callBrowse(map[string]any{
		"type":       "browse_project_files",
		"requestId":  "req-hidden",
		"sessionId":  sessionID,
		"showHidden": true,
	})
	if evHidden["error"] != "" {
		t.Fatalf("showHidden=true failed: %+v", evHidden)
	}
	hiddenMap := map[string]projectFileEntry{}
	for _, e := range evHidden["entries"].([]projectFileEntry) {
		hiddenMap[e.Name] = e
	}
	if !hiddenMap[".env"].Protected {
		t.Fatalf(".env must be marked protected=true: %+v", hiddenMap[".env"])
	}
	if !hiddenMap[".indirect"].Protected {
		t.Fatalf(".indirect must be marked protected=true: %+v", hiddenMap[".indirect"])
	}
	if hiddenMap[".env.example"].Protected {
		t.Fatalf(".env.example template must NOT be protected: %+v", hiddenMap[".env.example"])
	}
	if hiddenMap[".gitignore"].Protected {
		t.Fatalf(".gitignore must NOT be protected: %+v", hiddenMap[".gitignore"])
	}
	if _, ok := hiddenMap[".hidden_dir"]; !ok {
		t.Fatalf(".hidden_dir missing with showHidden=true")
	}

	// 3. Subfolder navigation (relative and absolute inside root) + parent computation.
	evSub := callBrowse(map[string]any{
		"type":      "browse_project_files",
		"requestId": "req-sub",
		"sessionId": sessionID,
		"path":      "AlphaDir/nested",
	})
	if evSub["error"] != "" {
		t.Fatalf("subfolder browse failed: %+v", evSub)
	}
	wantSubPath := filepath.Join(canonWS, "AlphaDir", "nested")
	wantParent := filepath.Join(canonWS, "AlphaDir")
	if evSub["path"] != wantSubPath || evSub["parent"] != wantParent || evSub["relPath"] != "AlphaDir/nested" {
		t.Fatalf("unexpected subfolder metadata: path=%v parent=%v relPath=%v", evSub["path"], evSub["parent"], evSub["relPath"])
	}
	subEntries := evSub["entries"].([]projectFileEntry)
	if len(subEntries) != 1 || subEntries[0].Name != "deep.go" || subEntries[0].RelPath != "AlphaDir/nested/deep.go" || subEntries[0].Kind != "code" {
		t.Fatalf("unexpected subfolder entries: %+v", subEntries)
	}

	// Navigate via absolute path inside root.
	evAbsSub := callBrowse(map[string]any{
		"type":      "browse_project_files",
		"requestId": "req-sub-abs",
		"sessionId": sessionID,
		"path":      wantSubPath,
	})
	if evAbsSub["error"] != "" || evAbsSub["relPath"] != "AlphaDir/nested" {
		t.Fatalf("absolute in-root browse failed: %+v", evAbsSub)
	}

	// 4. .git listing marks config and hooks protected; browsing into .git/hooks or .indirect is denied.
	evGit := callBrowse(map[string]any{
		"type":       "browse_project_files",
		"requestId":  "req-git",
		"sessionId":  sessionID,
		"path":       ".git",
		"showHidden": true,
	})
	if evGit["error"] != "" {
		t.Fatalf("browse .git failed: %+v", evGit)
	}
	gitMap := map[string]projectFileEntry{}
	for _, e := range evGit["entries"].([]projectFileEntry) {
		gitMap[e.Name] = e
	}
	if !gitMap["config"].Protected || !gitMap["hooks"].Protected {
		t.Fatalf(".git/config and .git/hooks must be protected: %+v", gitMap)
	}

	for _, denied := range []string{"..", "../outside", outsideDir, ".git/hooks", ".indirect"} {
		evDeny := callBrowse(map[string]any{
			"type":      "browse_project_files",
			"requestId": "req-deny-" + denied,
			"sessionId": sessionID,
			"path":      denied,
		})
		if evDeny["error"] == "" {
			t.Fatalf("expected browse error for %q, got success: %+v", denied, evDeny)
		}
	}
	if symlinksSupported {
		evEscapeDir := callBrowse(map[string]any{
			"type":      "browse_project_files",
			"requestId": "req-escape-dir",
			"sessionId": sessionID,
			"path":      "escape_dir",
		})
		if evEscapeDir["error"] == "" {
			t.Fatalf("expected browse error for symlink escaping root, got: %+v", evEscapeDir)
		}
	}

	// 5. Draft mode: projectId-only (no sessionId) works for registered project AND Home.
	evDraft := callBrowse(map[string]any{
		"type":      "browse_project_files",
		"requestId": "req-draft",
		"projectId": "proj-1",
	})
	if evDraft["error"] != "" || evDraft["root"] != canonWS || evDraft["parent"] != "" {
		t.Fatalf("projectId-only browse failed: %+v", evDraft)
	}

	evHome := callBrowse(map[string]any{
		"type":      "browse_project_files",
		"requestId": "req-home",
		"projectId": "home",
	})
	if evHome["error"] != "" || evHome["parent"] != "" || evHome["root"] == "" {
		t.Fatalf("Home projectId browse failed: %+v", evHome)
	}

	// 6. Deleted/purged session rejected cleanly.
	evPurged := callBrowse(map[string]any{
		"type":      "browse_project_files",
		"requestId": "req-purged",
		"sessionId": purgedID,
	})
	if errMsg, _ := evPurged["error"].(string); !strings.Contains(errMsg, "deleted") {
		t.Fatalf("expected deleted session error, got: %+v", evPurged)
	}

	// 7. Entry cap sets truncated=true cleanly.
	capDir := filepath.Join(ws, "many")
	if err := os.MkdirAll(capDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		writeTestFile(filepath.Join(capDir, fmt.Sprintf("f_%02d.txt", i)), []byte("x"))
	}
	listing, err := listConfinedProjectDir(canonWS, "many", false, []string{rootDir, slotDir}, 10)
	if err != nil {
		t.Fatalf("listConfinedProjectDir capped: %v", err)
	}
	if !listing.Truncated || len(listing.Entries) != 10 {
		t.Fatalf("expected truncated=true with 10 entries, got truncated=%v len=%d", listing.Truncated, len(listing.Entries))
	}
}

func TestGetSessionFileClassificationPathsAndSecurity(t *testing.T) {
	t.Parallel()
	baseTmp := t.TempDir()
	rootDir := filepath.Join(baseTmp, ".indirect-code")
	slotDir := filepath.Join(rootDir, "slots", "slot-a")
	ws := filepath.Join(baseTmp, "workspace")
	outsideDir := filepath.Join(baseTmp, "outside")
	for _, d := range []string{
		slotDir,
		ws,
		filepath.Join(ws, "src"),
		filepath.Join(ws, "sub"),
		filepath.Join(ws, ".git", "hooks"),
		filepath.Join(ws, ".indirect"),
		filepath.Join(ws, ".indirect-code", "slots", "slot-a"),
		outsideDir,
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	store := newDiskStore(slotDir)
	sessionID := "sess-file-1"
	swarmID := "swarm-filetest"
	brainDir := store.ensureBrainDir(sessionID)
	scratchDir := ensureSwarmScratchDir(rootDir, swarmID)
	pdfCacheEntryDir := filepath.Join(rootDir, "pdf_cache", strings.Repeat("b", 64))
	if err := os.MkdirAll(pdfCacheEntryDir, 0o700); err != nil {
		t.Fatal(err)
	}

	writeF := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Workspace test files across all kinds.
	tsBody := []byte("export function hello(name: string) {\n  return `hi ${name}`;\n}\n")
	writeF(filepath.Join(ws, "src", "app.ts"), tsBody)
	mdBody := []byte("# Title\n\nSome **markdown** with UTF-8: olá 🚀\n")
	writeF(filepath.Join(ws, "README.md"), mdBody)
	txtBody := []byte("line 1\nline 2\n")
	writeF(filepath.Join(ws, "notes.txt"), txtBody)
	hashBody := []byte("# C# Notes\n")
	writeF(filepath.Join(ws, "C#Notes.md"), hashBody)
	spaceFile := filepath.Join(ws, "sub", "my file.ts")
	writeF(spaceFile, []byte("const a = 42;\n"))

	pngBytes := makeSolidTestPNG(t, 80, 60, color.RGBA{R: 200, G: 50, B: 60, A: 255})
	writeF(filepath.Join(ws, "chart.png"), pngBytes)
	svgBytes := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="20" height="20"><circle cx="10" cy="10" r="8"/></svg>`)
	writeF(filepath.Join(ws, "diagram.svg"), svgBytes)
	pdfBytes := buildMinimalVectorQuadrantPDF()
	writeF(filepath.Join(ws, "spec.pdf"), pdfBytes)
	writeF(filepath.Join(ws, "magic_pdf_noext"), pdfBytes)
	writeF(filepath.Join(ws, "clip.mp4"), []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2'})
	writeF(filepath.Join(ws, "demo.webm"), []byte{0x1A, 0x45, 0xDF, 0xA3, 0x00, 0x01})
	writeF(filepath.Join(ws, "song.mp3"), []byte{'I', 'D', '3', 0x03, 0x00, 0x00})
	writeF(filepath.Join(ws, "voice.wav"), []byte("RIFF\x24\x00\x00\x00WAVEfmt "))
	binBytes := []byte{0x7F, 'E', 'L', 'F', 0x00, 0x01, 0xFF, 0xFE}
	writeF(filepath.Join(ws, "prog.bin"), binBytes)

	// Sparse >100 MiB binary file for size-ceiling rejection (takes ~0 disk space).
	hugeBin := filepath.Join(ws, "huge.bin")
	if hf, err := os.Create(hugeBin); err != nil {
		t.Fatal(err)
	} else {
		if _, err := hf.Write([]byte{0x00, 0x01, 0x02, 0x03}); err != nil {
			hf.Close()
			t.Fatal(err)
		}
		if err := hf.Truncate(sessionFileBinaryMaxBytes + 1); err != nil {
			hf.Close()
			t.Fatal(err)
		}
		_ = hf.Close()
	}

	// Brain, swarm scratch, and pdf_cache files.
	writeF(filepath.Join(brainDir, "brain-note.md"), []byte("brain findings\n"))
	writeF(filepath.Join(scratchDir, "shared.txt"), []byte("swarm shared\n"))
	pdfIndexPath := filepath.Join(pdfCacheEntryDir, "index.md")
	writeF(pdfIndexPath, []byte("# PDF Index\n"))

	// Protected / forbidden files.
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	writeF(outsideFile, []byte("top secret\n"))
	slotCfg := filepath.Join(slotDir, "config.json")
	writeF(slotCfg, []byte(`{"token":"secret"}`))
	writeF(filepath.Join(ws, ".env"), []byte("API_KEY=secret\n"))
	writeF(filepath.Join(ws, ".env.local"), []byte("DB_PASS=secret\n"))
	writeF(filepath.Join(ws, ".git", "config"), []byte("[remote \"origin\"]\n"))
	writeF(filepath.Join(ws, ".git", "hooks", "pre-commit"), []byte("#!/bin/sh\n"))
	writeF(filepath.Join(ws, ".indirect", "config.json"), []byte("{}\n"))
	writeF(filepath.Join(ws, ".indirect-code", "slots", "slot-a", "config.json"), []byte("{}\n"))
	writeF(filepath.Join(ws, "mcp_secrets.json"), []byte(`{"k":"v"}`))

	symlinksSupported := false
	if err := os.Symlink(outsideFile, filepath.Join(ws, "link_outside.txt")); err == nil {
		symlinksSupported = true
		if err := os.Symlink(filepath.Join(ws, ".env"), filepath.Join(ws, "link_env.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(ws, "notes.txt"), filepath.Join(brainDir, "link_to_ws.txt")); err != nil {
			t.Fatal(err)
		}
	}

	// Register session and project.
	if err := store.saveSessionSync(&SessionRecord{
		ID:          sessionID,
		CWD:         ws,
		Title:       "File Reader Test",
		Status:      "idle",
		SessionKind: SessionKindSwarmWorker,
		SwarmID:     swarmID,
		Options:     SessionOptions{Mode: "agentic", Access: "auto"},
		Skills:      map[string]skills.SessionSkill{"swarm_worker": {Active: true}},
	}); err != nil {
		t.Fatal(err)
	}
	purgedID := "sess-file-purged"
	markSessionPurged(slotDir, purgedID)

	projJSON, _ := json.Marshal([]ProjectEntry{{ID: "proj-1", Name: "Workspace", Path: ws}})
	writeF(filepath.Join(slotDir, "projects.json"), projJSON)
	projAct := newProjectsActor(slotDir)
	var projWg sync.WaitGroup
	projWg.Add(1)
	go projAct.run(&projWg)
	defer func() {
		projAct.control <- shutdownMsg{}
		projWg.Wait()
	}()

	cfgCell := &configCell{}
	cfgCell.store(&DaemonConfig{HostID: "test-host"})
	wsAct := newWSActor()
	srv := newWSServer(slotDir, cfgCell, nil, nil, projAct, nil, wsAct)
	defer srv.waitForLanes()

	callFile := func(req map[string]any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		srv.handleRaw(raw)
		select {
		case ev := <-wsAct.outbound:
			return ev.(map[string]any)
		default:
			t.Fatalf("expected session_file_data event, got none")
			return nil
		}
	}

	// 1. Code, Markdown, Text single-frame + SHA256.
	evTS := callFile(map[string]any{"type": "get_session_file", "requestId": "f-ts", "sessionId": sessionID, "path": "src/app.ts"})
	wantTSSum := sha256.Sum256(tsBody)
	if evTS["error"] != "" || evTS["kind"] != "code" || evTS["chunked"] != false || evTS["text"] != string(tsBody) || evTS["sha256"] != hex.EncodeToString(wantTSSum[:]) || evTS["relPath"] != "src/app.ts" {
		t.Fatalf("app.ts mismatch: %+v", evTS)
	}

	evMD := callFile(map[string]any{"type": "get_session_file", "requestId": "f-md", "sessionId": sessionID, "path": "README.md"})
	if evMD["error"] != "" || evMD["kind"] != "markdown" || evMD["mediaType"] != "text/markdown; charset=utf-8" || evMD["text"] != string(mdBody) {
		t.Fatalf("README.md mismatch: %+v", evMD)
	}

	evTxt := callFile(map[string]any{"type": "get_session_file", "requestId": "f-txt", "sessionId": sessionID, "path": "notes.txt"})
	if evTxt["error"] != "" || evTxt["kind"] != "text" || evTxt["text"] != string(txtBody) {
		t.Fatalf("notes.txt mismatch: %+v", evTxt)
	}

	// 2. Fragment (#L10-L25, #L10, ?query) stripping + literal '#' filename preservation.
	for _, p := range []string{"src/app.ts#L10-L25", "src/app.ts#L10", "src/app.ts?raw=1#L1-L3"} {
		evFrag := callFile(map[string]any{"type": "get_session_file", "requestId": "f-frag-" + p, "sessionId": sessionID, "path": p})
		if evFrag["error"] != "" || evFrag["text"] != string(tsBody) {
			t.Fatalf("fragment path %q failed: %+v", p, evFrag)
		}
	}
	evHash := callFile(map[string]any{"type": "get_session_file", "requestId": "f-hash", "sessionId": sessionID, "path": "C#Notes.md"})
	if evHash["error"] != "" || evHash["text"] != string(hashBody) {
		t.Fatalf("literal # filename failed: %+v", evHash)
	}

	// 3. file:/// URL with percent-encoded space + #L10-L25 fragment.
	slashSpace := filepath.ToSlash(spaceFile)
	var fileURL string
	if strings.HasPrefix(slashSpace, "/") {
		fileURL = "file://" + strings.ReplaceAll(url.PathEscape(slashSpace), "%2F", "/") + "#L1-L5"
	} else {
		fileURL = "file:///" + strings.ReplaceAll(strings.ReplaceAll(url.PathEscape(slashSpace), "%2F", "/"), "%3A", ":") + "#L1-L5"
	}
	evURL := callFile(map[string]any{"type": "get_session_file", "requestId": "f-url", "sessionId": sessionID, "path": fileURL})
	if evURL["error"] != "" || evURL["text"] != "const a = 42;\n" {
		t.Fatalf("file:// URL %q failed: %+v", fileURL, evURL)
	}

	// 4. $BRAIN_DIR, $SWARM_SCRATCH, pdf_cache resolution.
	for _, p := range []string{"$BRAIN_DIR/brain-note.md", "${BRAIN_DIR}/brain-note.md#L1"} {
		evB := callFile(map[string]any{"type": "get_session_file", "requestId": "f-brain", "sessionId": sessionID, "path": p})
		if evB["error"] != "" || evB["text"] != "brain findings\n" || evB["relPath"] != "$BRAIN_DIR/brain-note.md" {
			t.Fatalf("brain file %q failed: %+v", p, evB)
		}
	}
	evS := callFile(map[string]any{"type": "get_session_file", "requestId": "f-scratch", "sessionId": sessionID, "path": "$SWARM_SCRATCH/shared.txt"})
	if evS["error"] != "" || evS["text"] != "swarm shared\n" || evS["relPath"] != "$SWARM_SCRATCH/shared.txt" {
		t.Fatalf("scratch file failed: %+v", evS)
	}
	evPDFIdx := callFile(map[string]any{"type": "get_session_file", "requestId": "f-pdfcache", "sessionId": sessionID, "path": pdfIndexPath})
	if evPDFIdx["error"] != "" || evPDFIdx["text"] != "# PDF Index\n" || !strings.HasPrefix(evPDFIdx["relPath"].(string), "pdf_cache/") {
		t.Fatalf("pdf_cache file failed: %+v", evPDFIdx)
	}

	// 5. Image (PNG dimensions + SVG base64 & text), PDF (ext & magic), Video, Audio, Binary.
	evPNG := callFile(map[string]any{"type": "get_session_file", "requestId": "f-png", "sessionId": sessionID, "path": "chart.png"})
	if evPNG["error"] != "" || evPNG["kind"] != "image" || evPNG["mediaType"] != "image/png" || evPNG["width"] != 80 || evPNG["height"] != 60 {
		t.Fatalf("PNG metadata mismatch: %+v", evPNG)
	}
	decPNG, err := base64.StdEncoding.DecodeString(evPNG["data"].(string))
	if err != nil || !bytes.Equal(decPNG, pngBytes) {
		t.Fatalf("PNG bytes mismatch")
	}

	evSVG := callFile(map[string]any{"type": "get_session_file", "requestId": "f-svg", "sessionId": sessionID, "path": "diagram.svg"})
	if evSVG["error"] != "" || evSVG["kind"] != "image" || evSVG["mediaType"] != "image/svg+xml" || evSVG["text"] != string(svgBytes) {
		t.Fatalf("SVG mismatch: %+v", evSVG)
	}
	decSVG, err := base64.StdEncoding.DecodeString(evSVG["data"].(string))
	if err != nil || !bytes.Equal(decSVG, svgBytes) {
		t.Fatalf("SVG base64 data mismatch")
	}

	for _, p := range []string{"spec.pdf", "magic_pdf_noext"} {
		evP := callFile(map[string]any{"type": "get_session_file", "requestId": "f-pdf-" + p, "sessionId": sessionID, "path": p})
		if evP["error"] != "" || evP["kind"] != "pdf" || evP["mediaType"] != "application/pdf" {
			t.Fatalf("PDF %q failed: %+v", p, evP)
		}
	}

	mediaCases := []struct {
		path      string
		kind      string
		mediaType string
	}{
		{"clip.mp4", "video", "video/mp4"},
		{"demo.webm", "video", "video/webm"},
		{"song.mp3", "audio", "audio/mpeg"},
		{"voice.wav", "audio", "audio/wav"},
	}
	for _, mc := range mediaCases {
		evM := callFile(map[string]any{"type": "get_session_file", "requestId": "f-media-" + mc.path, "sessionId": sessionID, "path": mc.path})
		if evM["error"] != "" || evM["kind"] != mc.kind || evM["mediaType"] != mc.mediaType {
			t.Fatalf("media %q mismatch: %+v", mc.path, evM)
		}
	}

	evBin := callFile(map[string]any{"type": "get_session_file", "requestId": "f-bin", "sessionId": sessionID, "path": "prog.bin"})
	if evBin["error"] != "" || evBin["kind"] != "binary" {
		t.Fatalf("binary file mismatch: %+v", evBin)
	}
	decBin, err := base64.StdEncoding.DecodeString(evBin["data"].(string))
	if err != nil || !bytes.Equal(decBin, binBytes) {
		t.Fatalf("binary bytes mismatch")
	}

	// 6. projectId-only (draft mode) allows workspace ONLY, rejects brain & pdf_cache.
	evDraftOK := callFile(map[string]any{"type": "get_session_file", "requestId": "f-draft-ok", "projectId": "proj-1", "path": "src/app.ts"})
	if evDraftOK["error"] != "" || evDraftOK["text"] != string(tsBody) {
		t.Fatalf("projectId-only workspace read failed: %+v", evDraftOK)
	}
	for _, p := range []string{"$BRAIN_DIR/brain-note.md", pdfIndexPath} {
		evDraftDeny := callFile(map[string]any{"type": "get_session_file", "requestId": "f-draft-deny", "projectId": "proj-1", "path": p})
		if errMsg, _ := evDraftDeny["error"].(string); errMsg == "" {
			t.Fatalf("projectId-only mode must reject %q, got: %+v", p, evDraftDeny)
		}
	}

	// 7. Security & ceiling rejections (ALL MUST FAIL with zero leaked data/text).
	negCases := []struct {
		name      string
		sessionID string
		path      string
	}{
		{"outside_abs", sessionID, outsideFile},
		{"dotdot_escape", sessionID, "../outside/secret.txt"},
		{"dot_env", sessionID, ".env"},
		{"dot_env_fragment", sessionID, ".env#L1"},
		{"dot_env_local", sessionID, ".env.local"},
		{"git_config", sessionID, ".git/config"},
		{"git_hooks", sessionID, ".git/hooks/pre-commit"},
		{"indirect_dir", sessionID, ".indirect/config.json"},
		{"nested_daemon_cfg", sessionID, ".indirect-code/slots/slot-a/config.json"},
		{"slot_config", sessionID, slotCfg},
		{"mcp_secrets", sessionID, "mcp_secrets.json"},
		{"remote_file_url", sessionID, "file://evil.example/share/a.txt"},
		{"unc_path", sessionID, `\\server\share\a.txt`},
		{"protected_dir_git_hooks", sessionID, ".git/hooks"},
		{"protected_dir_indirect", sessionID, ".indirect"},
		{"over_100mib_binary", sessionID, "huge.bin"},
		{"purged_session", purgedID, "src/app.ts"},
	}
	if symlinksSupported {
		negCases = append(negCases,
			struct {
				name      string
				sessionID string
				path      string
			}{"symlink_outside", sessionID, "link_outside.txt"},
			struct {
				name      string
				sessionID string
				path      string
			}{"symlink_to_env", sessionID, "link_env.txt"},
			struct {
				name      string
				sessionID string
				path      string
			}{"brain_symlink_escape", sessionID, "$BRAIN_DIR/link_to_ws.txt"},
		)
	}
	for _, tc := range negCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			ev := callFile(map[string]any{
				"type":      "get_session_file",
				"requestId": "neg-" + tc.name,
				"sessionId": tc.sessionID,
				"path":      tc.path,
			})
			if ev["type"] != "session_file_data" {
				t.Fatalf("unexpected type: %+v", ev)
			}
			if errMsg, _ := ev["error"].(string); errMsg == "" {
				t.Fatalf("expected rejection for %s (%q), got success: %+v", tc.name, tc.path, ev)
			}
			if _, hasData := ev["data"]; hasData {
				t.Fatalf("rejected response leaked data: %+v", ev)
			}
			if _, hasText := ev["text"]; hasText {
				t.Fatalf("rejected response leaked text: %+v", ev)
			}
		})
	}
}

func TestGetSessionFileChunkedStreamingCancellationTextTruncationAndOffLane(t *testing.T) {
	t.Parallel()
	baseTmp := t.TempDir()
	rootDir := filepath.Join(baseTmp, ".indirect-code")
	slotDir := filepath.Join(rootDir, "slots", "slot-a")
	ws := filepath.Join(baseTmp, "workspace")
	for _, d := range []string{slotDir, ws} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	store := newDiskStore(slotDir)
	sessionID := "sess-chunk-1"
	if err := store.saveSessionSync(&SessionRecord{
		ID:      sessionID,
		CWD:     ws,
		Title:   "Chunked Test",
		Status:  "idle",
		Options: SessionOptions{Mode: "agentic", Access: "auto"},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. 3.5 MiB deterministic binary file (must stream in 4 chunks of 1 MiB).
	const binSize = 3*1024*1024 + 512*1024
	binPayload := make([]byte, binSize)
	for i := range binPayload {
		binPayload[i] = byte((i*31 + 7) & 0xFF)
	}
	// Put explicit NUL in first 8 KiB so it is guaranteed binary.
	binPayload[10] = 0
	if err := os.WriteFile(filepath.Join(ws, "stream.bin"), binPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	wantBinSum := sha256.Sum256(binPayload)
	wantBinHex := hex.EncodeToString(wantBinSum[:])

	// 2. >4 MiB UTF-8 text file with a 4-byte emoji (🚀) deliberately straddling
	//    byte offset 4 MiB (starts at 4194302 -> 2 bytes before 4 MiB, 2 bytes after).
	const textLimit = sessionFileTextMaxBytes // 4 MiB = 4194304
	var textBuf bytes.Buffer
	textBuf.Grow(textLimit + 1024)
	textBuf.Write(bytes.Repeat([]byte("a"), textLimit-2))
	textBuf.WriteString("🚀") // 4 bytes: F0 9F at [4194302..4194303], 9A 80 at [4194304..4194305]
	textBuf.Write(bytes.Repeat([]byte("z"), 500))
	bigTextBytes := textBuf.Bytes()
	if err := os.WriteFile(filepath.Join(ws, "big.txt"), bigTextBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	wantSnappedLen := textLimit - 2
	wantTextSum := sha256.Sum256(bigTextBytes[:wantSnappedLen])
	wantTextHex := hex.EncodeToString(wantTextSum[:])

	// 3. 10 MiB binary file for mid-stream cancel_file_read + backpressure test.
	const cancelBinSize = 10 << 20
	cancelBin := bytes.Repeat([]byte{0x00, 0xAB, 0xCD, 0xEF}, cancelBinSize/4)
	if err := os.WriteFile(filepath.Join(ws, "cancel10m.bin"), cancelBin, 0o600); err != nil {
		t.Fatal(err)
	}

	cfgCell := &configCell{}
	cfgCell.store(&DaemonConfig{HostID: "test-host"})
	wsAct := newWSActor()
	srv := newWSServer(slotDir, cfgCell, nil, nil, nil, nil, wsAct)
	defer srv.waitForLanes()

	dispatchJSON := func(m map[string]any) {
		t.Helper()
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		srv.dispatch(raw)
	}
	readEvent := func(timeout time.Duration) map[string]any {
		t.Helper()
		select {
		case rawEv := <-wsAct.outbound:
			return rawEv.(map[string]any)
		case <-time.After(timeout):
			t.Fatalf("timed out waiting for outbound event")
			return nil
		}
	}

	// --- Part A: Chunked binary streaming reassembly + SHA256 ---
	dispatchJSON(map[string]any{
		"type":      "get_session_file",
		"requestId": "req-chunk-bin",
		"sessionId": sessionID,
		"path":      "stream.bin",
	})
	hdr := readEvent(5 * time.Second)
	if hdr["type"] != "session_file_data" || hdr["error"] != "" || hdr["chunked"] != true || hdr["encoding"] != "base64" {
		t.Fatalf("unexpected chunked header: %+v", hdr)
	}
	if hdr["totalBytes"] != int64(binSize) || hdr["streamBytes"] != int64(binSize) || hdr["totalChunks"] != 4 || hdr["chunkSize"] != sessionFileChunkSize || hdr["truncated"] != false {
		t.Fatalf("unexpected chunked header sizes: %+v", hdr)
	}

	var reassembled bytes.Buffer
	var finalSHA string
	for idx := 0; idx < 4; idx++ {
		ch := readEvent(5 * time.Second)
		if ch["type"] != "session_file_chunk" || ch["requestId"] != "req-chunk-bin" || ch["chunkIndex"] != idx || ch["totalChunks"] != 4 {
			t.Fatalf("unexpected chunk %d: %+v", idx, ch)
		}
		dec, err := base64.StdEncoding.DecodeString(ch["data"].(string))
		if err != nil {
			t.Fatalf("decode chunk %d: %v", idx, err)
		}
		reassembled.Write(dec)
		wantDone := idx == 3
		if ch["done"] != wantDone {
			t.Fatalf("chunk %d done=%v, want %v", idx, ch["done"], wantDone)
		}
		if wantDone {
			finalSHA, _ = ch["sha256"].(string)
		}
	}
	if !bytes.Equal(reassembled.Bytes(), binPayload) {
		t.Fatalf("reassembled binary mismatch: got %d bytes, want %d", reassembled.Len(), len(binPayload))
	}
	if finalSHA != wantBinHex {
		t.Fatalf("reassembled sha256 = %q, want %q", finalSHA, wantBinHex)
	}

	// --- Part B: >4 MiB text truncation snapped on valid UTF-8 rune boundary ---
	dispatchJSON(map[string]any{
		"type":      "get_session_file",
		"requestId": "req-big-text",
		"sessionId": sessionID,
		"path":      "big.txt",
	})
	txtHdr := readEvent(5 * time.Second)
	if txtHdr["type"] != "session_file_data" || txtHdr["error"] != "" || txtHdr["kind"] != "text" || txtHdr["chunked"] != true || txtHdr["truncated"] != true {
		t.Fatalf("unexpected big text header: %+v", txtHdr)
	}
	if txtHdr["totalBytes"] != int64(len(bigTextBytes)) || txtHdr["streamBytes"] != int64(wantSnappedLen) {
		t.Fatalf("big text sizes mismatch: totalBytes=%v streamBytes=%v (want %d / %d)", txtHdr["totalBytes"], txtHdr["streamBytes"], len(bigTextBytes), wantSnappedLen)
	}
	totChunks := txtHdr["totalChunks"].(int)
	var textReassembled bytes.Buffer
	var textFinalSHA string
	for idx := 0; idx < totChunks; idx++ {
		ch := readEvent(5 * time.Second)
		dec, err := base64.StdEncoding.DecodeString(ch["data"].(string))
		if err != nil {
			t.Fatalf("decode text chunk %d: %v", idx, err)
		}
		textReassembled.Write(dec)
		if idx == totChunks-1 {
			if ch["done"] != true {
				t.Fatalf("final text chunk must set done=true")
			}
			textFinalSHA, _ = ch["sha256"].(string)
		}
	}
	if textReassembled.Len() != wantSnappedLen {
		t.Fatalf("snapped text length = %d, want %d", textReassembled.Len(), wantSnappedLen)
	}
	if !utf8.Valid(textReassembled.Bytes()) {
		t.Fatalf("truncated text is not valid UTF-8 (split multi-byte rune)")
	}
	if !bytes.Equal(textReassembled.Bytes(), bigTextBytes[:wantSnappedLen]) {
		t.Fatalf("truncated text bytes mismatch")
	}
	if textFinalSHA != wantTextHex {
		t.Fatalf("truncated text sha256 = %q, want %q", textFinalSHA, wantTextHex)
	}

	// --- Part C: Off-lane dispatch (blocked session lane must NOT block browse_project_files or get_session_file) ---
	laneEntered := make(chan struct{})
	laneRelease := make(chan struct{})
	defer close(laneRelease)
	lane := &dispatchLane{}
	srv.lanesMu.Lock()
	srv.lanes[sessionID] = lane
	srv.lanesMu.Unlock()
	lane.pushFn(func() {
		close(laneEntered)
		<-laneRelease
	}, func() {
		t.Error("unexpected busy on session lane")
	})
	<-laneEntered

	dispatchJSON(map[string]any{
		"type":      "browse_project_files",
		"requestId": "off-browse",
		"sessionId": sessionID,
	})
	dispatchJSON(map[string]any{
		"type":      "get_session_file",
		"requestId": "off-file",
		"sessionId": sessionID,
		"path":      "stream.bin",
	})
	// Actually read small file off-lane while session lane is blocked; verify both arrive quickly!
	// Drain the browse response + stream.bin header & 4 chunks (5 frames total for stream.bin + 1 for browse = 6 frames).
	gotBrowse := false
	gotFileDone := false
	for i := 0; i < 6; i++ {
		ev := readEvent(5 * time.Second)
		switch ev["type"] {
		case "project_files":
			if ev["requestId"] == "off-browse" && ev["error"] == "" {
				gotBrowse = true
			}
		case "session_file_chunk":
			if ev["requestId"] == "off-file" && ev["done"] == true {
				gotFileDone = true
			}
		}
	}
	if !gotBrowse || !gotFileDone {
		t.Fatalf("off-lane dispatch failed while session lane blocked: gotBrowse=%v gotFileDone=%v", gotBrowse, gotFileDone)
	}

	// --- Part D: Mid-stream cancel_file_read + small-outbox backpressure (zero dropped frames) ---
	smallWS := &wsActor{
		outbound:   make(chan any, 4), // highWater = 3; paces a 10-chunk stream!
		control:    make(chan any, controlCap),
		send:       func(any) error { return nil },
		resync:     map[string]bool{},
		subscribed: map[string]bool{},
	}
	srvCancel := newWSServer(slotDir, cfgCell, nil, nil, nil, nil, smallWS)
	defer srvCancel.waitForLanes()

	dispatchCancelSrv := func(m map[string]any) {
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		srvCancel.dispatch(raw)
	}

	dispatchCancelSrv(map[string]any{
		"type":      "get_session_file",
		"requestId": "req-cancel-10m",
		"sessionId": sessionID,
		"path":      "cancel10m.bin",
	})

	// Read header + chunk 0; worker is now paced on the 4-slot outbox.
	select {
	case rawEv := <-smallWS.outbound:
		ev := rawEv.(map[string]any)
		if ev["type"] != "session_file_data" || ev["chunked"] != true || ev["totalChunks"] != 10 {
			t.Fatalf("expected 10-chunk header, got %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for header on paced stream")
	}
	select {
	case rawEv := <-smallWS.outbound:
		ev := rawEv.(map[string]any)
		if ev["type"] != "session_file_chunk" || ev["chunkIndex"] != 0 {
			t.Fatalf("expected chunk 0, got %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for chunk 0 on paced stream")
	}

	// Cancel mid-stream!
	dispatchCancelSrv(map[string]any{
		"type":      "cancel_file_read",
		"requestId": "req-cancel-10m",
	})

	// Drain until we see the terminal cancelled chunk.
	sawCancelled := false
	chunksReceived := 1
	deadline := time.After(5 * time.Second)
	for !sawCancelled {
		select {
		case rawEv := <-smallWS.outbound:
			ev := rawEv.(map[string]any)
			if ev["type"] != "session_file_chunk" {
				t.Fatalf("unexpected frame during cancel drain: %+v", ev)
			}
			if ev["cancelled"] == true && ev["done"] == true {
				sawCancelled = true
			} else {
				chunksReceived++
			}
		case <-deadline:
			t.Fatalf("timed out waiting for cancelled terminal chunk (chunksReceived=%d)", chunksReceived)
		}
	}
	if chunksReceived >= 10 {
		t.Fatalf("expected stream to stop before all 10 chunks, received %d", chunksReceived)
	}
	if smallWS.dropped.Load() != 0 {
		t.Fatalf("expected zero dropped frames under backpressure, got %d", smallWS.dropped.Load())
	}

	// Verify Windows MSYS path handling on Windows for get_session_file too.
	if runtime.GOOS == "windows" {
		slashWS := filepath.ToSlash(filepath.Join(ws, "big.txt"))
		if len(slashWS) >= 3 && slashWS[1] == ':' {
			msysPath := "/" + strings.ToLower(slashWS[:1]) + slashWS[2:]
			cand, err := normalizeAndResolveSessionFilePath(msysPath+"#L1-L2", ws, "", "")
			if err != nil || !strings.EqualFold(filepath.Clean(cand), filepath.Clean(filepath.Join(ws, "big.txt"))) {
				t.Fatalf("MSYS path normalization failed for %q -> %q (err=%v)", msysPath, cand, err)
			}
		}
	}
}

func TestSessionFileHomeNestedDaemonSubtreesChunkedImageAndUTF8Sniff(t *testing.T) {
	t.Parallel()
	// Simulate Home (~) as the project workspace with ~/.indirect-code nested inside it!
	fakeHome := t.TempDir()
	rootDir := filepath.Join(fakeHome, ".indirect-code")
	slotDir := filepath.Join(rootDir, "slots", "slot-a")
	otherBrain := filepath.Join(rootDir, "brain", "sess-other")
	pdfCacheEntry := filepath.Join(rootDir, "pdf_cache", strings.Repeat("c", 64))
	for _, d := range []string{slotDir, otherBrain, pdfCacheEntry} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	store := newDiskStore(slotDir)
	sessionID := "sess-home-nested"
	brainDir := store.ensureBrainDir(sessionID)
	if err := store.saveSessionSync(&SessionRecord{
		ID:      sessionID,
		CWD:     fakeHome,
		Title:   "Home Session",
		Status:  "idle",
		Options: SessionOptions{Mode: "agentic", Access: "auto"},
	}); err != nil {
		t.Fatal(err)
	}

	writeF := func(p string, b []byte) {
		t.Helper()
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeF(filepath.Join(fakeHome, "hello.md"), []byte("# Home Note\n"))
	writeF(filepath.Join(brainDir, "report.md"), []byte("brain report ok\n"))
	writeF(filepath.Join(otherBrain, "secret.md"), []byte("other session secret\n"))
	writeF(filepath.Join(slotDir, "config.json"), []byte(`{"secret":"token"}`))
	writeF(filepath.Join(pdfCacheEntry, "index.md"), []byte("pdf cache index\n"))

	// Create a >8 KiB UTF-8 file where a 4-byte emoji straddles byte 8192 (the sniff boundary).
	var sniffStraddle bytes.Buffer
	sniffStraddle.Write(bytes.Repeat([]byte("x"), sessionFileSniffBytes-2))
	sniffStraddle.WriteString("🚀")
	sniffStraddle.WriteString("\ntail text\n")
	writeF(filepath.Join(fakeHome, "utf8_boundary.txt"), sniffStraddle.Bytes())

	// Create a >1.5 MiB valid BMP (768x768 -> ~1.77 MiB) to test chunked image dimension decoding.
	var bmpBuf bytes.Buffer
	bigImg := image.NewRGBA(image.Rect(0, 0, 768, 768))
	if err := bmp.Encode(&bmpBuf, bigImg); err != nil {
		t.Fatal(err)
	}
	if bmpBuf.Len() <= sessionFileSingleFrameMaxBytes {
		t.Fatalf("expected test BMP > %d bytes, got %d", sessionFileSingleFrameMaxBytes, bmpBuf.Len())
	}
	writeF(filepath.Join(fakeHome, "large.bmp"), bmpBuf.Bytes())

	cfgCell := &configCell{}
	cfgCell.store(&DaemonConfig{HostID: "test-host"})
	wsAct := newWSActor()
	srv := newWSServer(slotDir, cfgCell, nil, nil, nil, nil, wsAct)
	defer srv.waitForLanes()

	callRaw := func(req map[string]any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		srv.handleRaw(raw)
		return (<-wsAct.outbound).(map[string]any)
	}

	// 1. Browsing fakeHome marks .indirect-code protected and blocks entering .indirect-code.
	evBrowse := callRaw(map[string]any{
		"type":       "browse_project_files",
		"requestId":  "home-browse",
		"sessionId":  sessionID,
		"showHidden": true,
	})
	if evBrowse["error"] != "" {
		t.Fatalf("browse fakeHome failed: %+v", evBrowse)
	}
	foundDaemonDir := false
	for _, e := range evBrowse["entries"].([]projectFileEntry) {
		if e.Name == ".indirect-code" {
			foundDaemonDir = true
			if !e.Protected {
				t.Fatalf(".indirect-code in Home listing must be protected=true: %+v", e)
			}
		}
	}
	if !foundDaemonDir {
		t.Fatalf("expected .indirect-code in Home hidden listing")
	}
	evBrowseDaemon := callRaw(map[string]any{
		"type":       "browse_project_files",
		"requestId":  "home-browse-daemon",
		"sessionId":  sessionID,
		"path":       ".indirect-code",
		"showHidden": true,
	})
	if evBrowseDaemon["error"] == "" {
		t.Fatalf("browsing into .indirect-code from Home must be rejected: %+v", evBrowseDaemon)
	}

	// 2. Reading own $BRAIN_DIR and pdf_cache from Home session SUCCEEDS!
	evBrain := callRaw(map[string]any{
		"type":      "get_session_file",
		"requestId": "home-brain",
		"sessionId": sessionID,
		"path":      "$BRAIN_DIR/report.md",
	})
	if evBrain["error"] != "" || evBrain["text"] != "brain report ok\n" || evBrain["relPath"] != "$BRAIN_DIR/report.md" {
		t.Fatalf("Home session $BRAIN_DIR read failed: %+v", evBrain)
	}
	evPDF := callRaw(map[string]any{
		"type":      "get_session_file",
		"requestId": "home-pdf",
		"sessionId": sessionID,
		"path":      filepath.Join(pdfCacheEntry, "index.md"),
	})
	if evPDF["error"] != "" || evPDF["text"] != "pdf cache index\n" {
		t.Fatalf("Home session pdf_cache read failed: %+v", evPDF)
	}

	// 3. Reading daemon config or ANOTHER session's brain from Home session is REJECTED!
	for _, forbidden := range []string{
		".indirect-code/slots/slot-a/config.json",
		".indirect-code/brain/sess-other/secret.md",
	} {
		evDeny := callRaw(map[string]any{
			"type":      "get_session_file",
			"requestId": "home-deny-" + forbidden,
			"sessionId": sessionID,
			"path":      forbidden,
		})
		if errMsg, _ := evDeny["error"].(string); errMsg == "" {
			t.Fatalf("Home session must reject %q, got: %+v", forbidden, evDeny)
		}
	}

	// 4. UTF-8 multi-byte rune straddling the 8 KiB sniff boundary stays kind="text" (not binary).
	evSniff := callRaw(map[string]any{
		"type":      "get_session_file",
		"requestId": "sniff-utf8",
		"sessionId": sessionID,
		"path":      "utf8_boundary.txt",
	})
	if evSniff["error"] != "" || evSniff["kind"] != "text" || evSniff["text"] != sniffStraddle.String() {
		t.Fatalf("UTF-8 8KiB boundary misclassified: kind=%v err=%v", evSniff["kind"], evSniff["error"])
	}

	// 5. Chunked >1.5 MiB BMP decodes header width/height cleanly.
	rawBMPReq, _ := json.Marshal(map[string]any{
		"type":      "get_session_file",
		"requestId": "chunk-bmp",
		"sessionId": sessionID,
		"path":      "large.bmp",
	})
	srv.handleRaw(rawBMPReq)
	bmpHdr := (<-wsAct.outbound).(map[string]any)
	if bmpHdr["error"] != "" || bmpHdr["kind"] != "image" || bmpHdr["mediaType"] != "image/bmp" || bmpHdr["chunked"] != true || bmpHdr["width"] != 768 || bmpHdr["height"] != 768 {
		t.Fatalf("chunked BMP header mismatch: %+v", bmpHdr)
	}
	totBMPChunks := bmpHdr["totalChunks"].(int)
	for i := 0; i < totBMPChunks; i++ {
		<-wsAct.outbound
	}

	// 6. trimIncompleteUTF8Tail edge cases across 1..4-byte runes and invalid UTF-8.
	if got := trimIncompleteUTF8Tail([]byte("abc")); string(got) != "abc" {
		t.Fatalf("ASCII trimmed unexpectedly: %q", got)
	}
	if got := trimIncompleteUTF8Tail([]byte("abc\xC3")); string(got) != "abc" {
		t.Fatalf("1/2-byte rune not trimmed: %x", got)
	}
	if got := trimIncompleteUTF8Tail([]byte("abc\xC3\xA9")); string(got) != "abcé" {
		t.Fatalf("complete 2-byte rune trimmed: %x", got)
	}
	if got := trimIncompleteUTF8Tail([]byte("abc\xE2\x82")); string(got) != "abc" {
		t.Fatalf("2/3-byte rune not trimmed: %x", got)
	}
	if got := trimIncompleteUTF8Tail([]byte("abc\xF0\x9F\x9A")); string(got) != "abc" {
		t.Fatalf("3/4-byte rune not trimmed: %x", got)
	}
	if got := trimIncompleteUTF8Tail([]byte("abc\xF0\x9F\x9A\x80")); string(got) != "abc🚀" {
		t.Fatalf("complete 4-byte rune trimmed: %x", got)
	}
	if got := trimIncompleteUTF8Tail([]byte{0xFF, 0xFE, 0xFD}); utf8.Valid(got) {
		t.Fatalf("invalid binary bytes must stay invalid UTF-8")
	}

	// 7. cancelAllFileReads cancels tracked contexts cleanly.
	ctxA, tokA := srv.registerFileReadCancel("req-a")
	ctxB, tokB := srv.registerFileReadCancel("")
	srv.cancelAllFileReads()
	if ctxA.Err() == nil || ctxB.Err() == nil {
		t.Fatalf("cancelAllFileReads did not cancel active contexts: A=%v B=%v", ctxA.Err(), ctxB.Err())
	}
	srv.finishFileReadCancel("req-a", tokA)
	srv.finishFileReadCancel("", tokB)
}

func TestGetSessionFileRangeStreamingAndSecurity(t *testing.T) {
	t.Parallel()
	baseTmp := t.TempDir()
	rootDir := filepath.Join(baseTmp, ".indirect-code")
	slotDir := filepath.Join(rootDir, "slots", "slot-a")
	ws := filepath.Join(baseTmp, "workspace")
	outsideDir := filepath.Join(baseTmp, "outside")
	sessionID := "sess-range-1"
	brainDir := filepath.Join(rootDir, "brain", sessionID)
	for _, d := range []string{slotDir, ws, outsideDir, brainDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// Build deterministic 600 KiB pseudo-MP4 payload (> 2 x 256 KiB chunks).
	videoBytes := make([]byte, 600*1024)
	copy(videoBytes, []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'})
	for i := 12; i < len(videoBytes); i++ {
		videoBytes[i] = byte((i*31 + 17) & 0xFF)
	}
	zipBytes := make([]byte, 300*1024)
	copy(zipBytes, []byte{'P', 'K', 0x03, 0x04})
	for i := 4; i < len(zipBytes); i++ {
		zipBytes[i] = byte((i*13 + 7) & 0xFF)
	}

	for path, data := range map[string][]byte{
		filepath.Join(ws, "clip.mp4"):         videoBytes,
		filepath.Join(ws, "archive.zip"):      zipBytes,
		filepath.Join(ws, ".env"):             []byte("API_KEY=supersecret\n"),
		filepath.Join(outsideDir, "nope.mp4"): videoBytes[:1024],
		filepath.Join(brainDir, "notes.md"):   []byte("# Brain note\n"),
		filepath.Join(brainDir, "render.mp4"): videoBytes[:4096],
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	projJSON, _ := json.Marshal([]ProjectEntry{{ID: "proj-r", Name: "WS", Path: ws}})
	if err := os.WriteFile(filepath.Join(slotDir, "projects.json"), projJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	projAct := newProjectsActor(slotDir)
	var projWg sync.WaitGroup
	projWg.Add(1)
	go projAct.run(&projWg)
	defer func() {
		projAct.control <- shutdownMsg{}
		projWg.Wait()
	}()

	store := newDiskStore(slotDir)
	if err := store.saveSessionSync(&SessionRecord{
		ID:      sessionID,
		CWD:     ws,
		Title:   "Range Stream Test",
		Status:  "idle",
		Options: SessionOptions{Mode: "agentic", Access: "auto"},
	}); err != nil {
		t.Fatal(err)
	}

	cfgCell := &configCell{}
	cfgCell.store(&DaemonConfig{HostID: "test-host"})
	wsAct := newWSActor()
	srv := newWSServer(slotDir, cfgCell, nil, nil, projAct, nil, wsAct)
	defer srv.waitForLanes()

	readAllStream := func(req map[string]any) (map[string]any, []byte) {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		srv.handleRaw(raw)
		var head map[string]any
		select {
		case ev := <-wsAct.outbound:
			head = ev.(map[string]any)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for range head for %+v", req)
		}
		if head["type"] != "session_file_range_head" {
			t.Fatalf("expected session_file_range_head, got %+v", head)
		}
		status, _ := head["status"].(int)
		length, _ := head["length"].(int64)
		headOnly, _ := req["headOnly"].(bool)
		if headOnly || status >= 400 || length == 0 {
			return head, nil
		}
		var out bytes.Buffer
		for {
			select {
			case ev := <-wsAct.outbound:
				m := ev.(map[string]any)
				if m["type"] != "session_file_range_chunk" {
					t.Fatalf("expected session_file_range_chunk, got %+v", m)
				}
				if b64, _ := m["data"].(string); b64 != "" {
					part, err := base64.StdEncoding.DecodeString(b64)
					if err != nil {
						t.Fatalf("bad chunk base64: %v", err)
					}
					out.Write(part)
				}
				if done, _ := m["done"].(bool); done {
					return head, out.Bytes()
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for range chunks (got %d/%d bytes)", out.Len(), length)
			}
		}
	}

	// 1. HEAD metadata probe on 600 KiB MP4 emits zero chunks.
	headMeta, bodyMeta := readAllStream(map[string]any{
		"type":      "get_session_file_range",
		"requestId": "rng-head",
		"sessionId": sessionID,
		"path":      "clip.mp4",
		"headOnly":  true,
	})
	if headMeta["status"] != 200 || headMeta["totalBytes"] != int64(len(videoBytes)) || headMeta["kind"] != "video" || headMeta["mediaType"] != "video/mp4" || len(bodyMeta) != 0 {
		t.Fatalf("unexpected HEAD response: %+v bodyLen=%d", headMeta, len(bodyMeta))
	}
	select {
	case extra := <-wsAct.outbound:
		t.Fatalf("HEAD must not emit chunks, got %+v", extra)
	default:
	}

	// 2. Bounded Range crossing multiple 256 KiB chunks returns exact bytes (206).
	head206, body206 := readAllStream(map[string]any{
		"type":      "get_session_file_range",
		"requestId": "rng-206",
		"sessionId": sessionID,
		"path":      "clip.mp4",
		"hasRange":  true,
		"start":     1000,
		"end":       300000,
	})
	if head206["status"] != 206 || head206["partial"] != true || head206["start"] != int64(1000) || head206["end"] != int64(300000) || head206["length"] != int64(299001) {
		t.Fatalf("unexpected 206 head: %+v", head206)
	}
	if !bytes.Equal(body206, videoBytes[1000:300001]) {
		t.Fatalf("bounded range byte mismatch: got %d bytes", len(body206))
	}

	// 3. Suffix Range (last 1024 bytes).
	headSuf, bodySuf := readAllStream(map[string]any{
		"type":      "get_session_file_range",
		"requestId": "rng-suffix",
		"sessionId": sessionID,
		"path":      "clip.mp4",
		"hasRange":  true,
		"suffix":    1024,
	})
	wantStart := int64(len(videoBytes) - 1024)
	if headSuf["status"] != 206 || headSuf["start"] != wantStart || headSuf["end"] != int64(len(videoBytes)-1) {
		t.Fatalf("unexpected suffix head: %+v", headSuf)
	}
	if !bytes.Equal(bodySuf, videoBytes[len(videoBytes)-1024:]) {
		t.Fatalf("suffix range byte mismatch")
	}

	// 4. Out-of-bounds Range returns 416.
	head416, _ := readAllStream(map[string]any{
		"type":      "get_session_file_range",
		"requestId": "rng-416",
		"sessionId": sessionID,
		"path":      "clip.mp4",
		"hasRange":  true,
		"start":     len(videoBytes) + 500,
		"end":       -1,
	})
	if head416["status"] != 416 || head416["totalBytes"] != int64(len(videoBytes)) {
		t.Fatalf("expected 416 head, got %+v", head416)
	}

	// 5. Full download stream (hasRange=false) on archive.zip.
	headZip, bodyZip := readAllStream(map[string]any{
		"type":      "get_session_file_range",
		"requestId": "rng-zip",
		"projectId": "proj-r",
		"path":      "archive.zip",
		"hasRange":  false,
	})
	if headZip["status"] != 200 || headZip["partial"] != false || headZip["kind"] != "binary" {
		t.Fatalf("unexpected full zip head: %+v", headZip)
	}
	if !bytes.Equal(bodyZip, zipBytes) {
		t.Fatalf("full zip download byte mismatch: got %d bytes", len(bodyZip))
	}

	// 6. Security: protected .env, outside path, and brain text file are rejected (403);
	// brain binary video is allowed.
	for _, tc := range []struct {
		name string
		path string
	}{
		{"env", ".env"},
		{"outside", filepath.Join(outsideDir, "nope.mp4")},
		{"brain-text", filepath.Join(brainDir, "notes.md")},
	} {
		headDeny, _ := readAllStream(map[string]any{
			"type":      "get_session_file_range",
			"requestId": "rng-deny-" + tc.name,
			"sessionId": sessionID,
			"path":      tc.path,
			"headOnly":  true,
		})
		if headDeny["status"] != 403 {
			t.Fatalf("case %s expected 403, got %+v", tc.name, headDeny)
		}
	}

	headBrainVid, bodyBrainVid := readAllStream(map[string]any{
		"type":      "get_session_file_range",
		"requestId": "rng-brain-mp4",
		"sessionId": sessionID,
		"path":      filepath.Join(brainDir, "render.mp4"),
		"hasRange":  true,
		"start":     0,
		"end":       511,
	})
	if headBrainVid["status"] != 206 || !bytes.Equal(bodyBrainVid, videoBytes[:512]) {
		t.Fatalf("brain binary mp4 range failed: head=%+v len=%d", headBrainVid, len(bodyBrainVid))
	}
}

func TestGetSessionFileRangeSuffixClampBrainGuardFullCapMKVAndMidTruncation(t *testing.T) {
	t.Parallel()
	baseTmp := t.TempDir()
	rootDir := filepath.Join(baseTmp, ".indirect-code")
	slotDir := filepath.Join(rootDir, "slots", "slot-a")
	ws := filepath.Join(baseTmp, "workspace")
	sessionID := "sess-range-edge"
	brainDir := filepath.Join(rootDir, "brain", sessionID)
	for _, d := range []string{slotDir, ws, brainDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// 1. 10 MiB deterministic binary file to verify suffix > 8 MiB returns EXACT tail 8 MiB.
	const tenMiB = 10 << 20
	bigBuf := make([]byte, tenMiB)
	bigBuf[0] = 0x00 // ensure binary
	for i := 1; i < len(bigBuf); i++ {
		bigBuf[i] = byte((i*17 + 3) & 0xFF)
	}
	copy(bigBuf[tenMiB-16:], []byte("EXACT_TAIL_MARKS"))
	if err := os.WriteFile(filepath.Join(ws, "tail10m.bin"), bigBuf, 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. MKV video file for video/x-matroska MIME check.
	if err := os.WriteFile(filepath.Join(ws, "movie.mkv"), []byte{0x1A, 0x45, 0xDF, 0xA3, 0x01, 0x02, 0x03, 0x04}, 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Sparse >256 MiB file for non-Range 413 cap (HEAD still returns 200).
	hugePath := filepath.Join(ws, "huge260m.bin")
	if hf, err := os.Create(hugePath); err != nil {
		t.Fatal(err)
	} else {
		_, _ = hf.Write([]byte{0x00, 0x01, 0x02, 0x03})
		if err := hf.Truncate(sessionFileRangeMaxFullDownload + 4096); err != nil {
			hf.Close()
			t.Fatal(err)
		}
		_ = hf.Close()
	}

	// 4. Brain files: binary & SVG MUST be rejected (403); raster PNG & PDF MUST be allowed.
	for p, b := range map[string][]byte{
		filepath.Join(brainDir, "raw.bin"):     {0x00, 0x01, 0x02, 0xFF, 's', 'e', 'c', 'r', 'e', 't'},
		filepath.Join(brainDir, "diagram.svg"): []byte(`<svg xmlns="http://www.w3.org/2000/svg"><text>secret</text></svg>`),
		filepath.Join(brainDir, "plot.png"):    makeSolidTestPNG(t, 8, 8, color.RGBA{R: 1, G: 2, B: 3, A: 255}),
		filepath.Join(brainDir, "report.pdf"):  buildMinimalVectorQuadrantPDF(),
	} {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	store := newDiskStore(slotDir)
	if err := store.saveSessionSync(&SessionRecord{
		ID:      sessionID,
		CWD:     ws,
		Title:   "Range Edge Test",
		Status:  "idle",
		Options: SessionOptions{Mode: "agentic", Access: "auto"},
	}); err != nil {
		t.Fatal(err)
	}

	cfgCell := &configCell{}
	cfgCell.store(&DaemonConfig{HostID: "test-host"})
	wsAct := newWSActor()
	srv := newWSServer(slotDir, cfgCell, nil, nil, nil, nil, wsAct)
	defer srv.waitForLanes()

	readStream := func(req map[string]any) (map[string]any, []byte) {
		t.Helper()
		raw, _ := json.Marshal(req)
		srv.dispatch(raw)
		var head map[string]any
		select {
		case ev := <-wsAct.outbound:
			head = ev.(map[string]any)
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for head for %+v", req)
		}
		status, _ := head["status"].(int)
		length, _ := head["length"].(int64)
		headOnly, _ := req["headOnly"].(bool)
		if headOnly || status >= 400 || length == 0 {
			return head, nil
		}
		var out bytes.Buffer
		for {
			select {
			case ev := <-wsAct.outbound:
				m := ev.(map[string]any)
				if b64, _ := m["data"].(string); b64 != "" {
					part, err := base64.StdEncoding.DecodeString(b64)
					if err != nil {
						t.Fatal(err)
					}
					out.Write(part)
				}
				if done, _ := m["done"].(bool); done {
					return head, out.Bytes()
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for range chunks (got %d/%d bytes)", out.Len(), length)
			}
		}
	}

	// A. Suffix Range > 8 MiB clamps from tail: returns exact last 8 MiB!
	headTail, bodyTail := readStream(map[string]any{
		"type":      "get_session_file_range",
		"requestId": "rng-suffix-9m",
		"sessionId": sessionID,
		"path":      "tail10m.bin",
		"hasRange":  true,
		"suffix":    9 << 20, // > 8 MiB cap
	})
	wantStart := int64(tenMiB - sessionFileRangeMaxWindow)
	wantEnd := int64(tenMiB - 1)
	if headTail["status"] != 206 || headTail["start"] != wantStart || headTail["end"] != wantEnd || headTail["length"] != int64(sessionFileRangeMaxWindow) {
		t.Fatalf("suffix > 8 MiB head mismatch: got start=%v end=%v len=%v status=%v, want start=%d end=%d len=%d",
			headTail["start"], headTail["end"], headTail["length"], headTail["status"], wantStart, wantEnd, sessionFileRangeMaxWindow)
	}
	if !bytes.Equal(bodyTail, bigBuf[wantStart:]) {
		t.Fatalf("suffix > 8 MiB bytes did not match exact tail 8 MiB (got len=%d)", len(bodyTail))
	}

	// B. MKV mediaType is video/x-matroska.
	headMKV, _ := readStream(map[string]any{
		"type":      "get_session_file_range",
		"requestId": "rng-mkv",
		"sessionId": sessionID,
		"path":      "movie.mkv",
		"headOnly":  true,
	})
	if headMKV["status"] != 200 || headMKV["kind"] != "video" || headMKV["mediaType"] != "video/x-matroska" {
		t.Fatalf("unexpected mkv head: %+v", headMKV)
	}

	// C. Non-Range full download >256 MiB returns 413; HEAD still returns 200.
	headHuge413, _ := readStream(map[string]any{
		"type":      "get_session_file_range",
		"requestId": "rng-huge-413",
		"sessionId": sessionID,
		"path":      "huge260m.bin",
		"hasRange":  false,
	})
	if headHuge413["status"] != 413 {
		t.Fatalf("expected 413 for >256 MiB full download, got %+v", headHuge413)
	}
	headHugeProbe, _ := readStream(map[string]any{
		"type":      "get_session_file_range",
		"requestId": "rng-huge-head",
		"sessionId": sessionID,
		"path":      "huge260m.bin",
		"headOnly":  true,
	})
	if headHugeProbe["status"] != 200 {
		t.Fatalf("expected 200 for >256 MiB HEAD probe, got %+v", headHugeProbe)
	}

	// D. Brain binary and SVG rejected with 403; raster PNG & PDF allowed.
	for _, p := range []string{
		filepath.Join(brainDir, "raw.bin"),
		filepath.Join(brainDir, "diagram.svg"),
	} {
		h, _ := readStream(map[string]any{
			"type":      "get_session_file_range",
			"requestId": "rng-brain-deny-" + filepath.Base(p),
			"sessionId": sessionID,
			"path":      p,
			"headOnly":  true,
		})
		if h["status"] != 403 {
			t.Fatalf("expected 403 for brain file %q, got %+v", p, h)
		}
	}
	for _, p := range []string{
		filepath.Join(brainDir, "plot.png"),
		filepath.Join(brainDir, "report.pdf"),
	} {
		h, _ := readStream(map[string]any{
			"type":      "get_session_file_range",
			"requestId": "rng-brain-ok-" + filepath.Base(p),
			"sessionId": sessionID,
			"path":      p,
			"headOnly":  true,
		})
		if h["status"] != 200 {
			t.Fatalf("expected 200 for allowed brain media %q, got %+v", p, h)
		}
	}

	// E. Mid-stream truncation emits explicit error on terminal chunk (never silent done=true).
	truncPath := filepath.Join(ws, "shrink.bin")
	truncPayload := make([]byte, 2<<20) // 2 MiB = 8 chunks of 256 KiB
	truncPayload[0] = 0x00
	if err := os.WriteFile(truncPath, truncPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	smallWS := &wsActor{
		outbound:   make(chan any, 2), // paces stream so we can truncate while streaming
		control:    make(chan any, controlCap),
		send:       func(any) error { return nil },
		resync:     map[string]bool{},
		subscribed: map[string]bool{},
	}
	srvTrunc := newWSServer(slotDir, cfgCell, nil, nil, nil, nil, smallWS)
	defer srvTrunc.waitForLanes()

	reqRaw, _ := json.Marshal(map[string]any{
		"type":      "get_session_file_range",
		"requestId": "rng-mid-trunc",
		"sessionId": sessionID,
		"path":      "shrink.bin",
		"hasRange":  false,
	})
	srvTrunc.dispatch(reqRaw)

	// Consume head + chunk 0 while worker is blocked trying to send subsequent chunks.
	select {
	case ev := <-smallWS.outbound:
		m := ev.(map[string]any)
		if m["type"] != "session_file_range_head" || m["status"] != 200 {
			t.Fatalf("unexpected head for truncation test: %+v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for head in truncation test")
	}
	// Truncate the file to 300 KiB (well below 2 MiB, mid-chunk!).
	if err := os.Truncate(truncPath, 300*1024); err != nil {
		t.Fatalf("os.Truncate failed: %v", err)
	}
	var terminalErr string
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-smallWS.outbound:
			m := ev.(map[string]any)
			if done, _ := m["done"].(bool); done {
				terminalErr, _ = m["error"].(string)
				goto doneTrunc
			}
		case <-deadline:
			t.Fatal("timed out draining truncated stream")
		}
	}
doneTrunc:
	if !strings.Contains(terminalErr, "truncated") {
		t.Fatalf("mid-stream truncation terminal error = %q, want 'file truncated during read'", terminalErr)
	}
}

func TestFolderCitationsGetSessionFileRangeAndBrowseSessionSubtrees(t *testing.T) {
	t.Parallel()
	baseTmp := t.TempDir()
	rootDir := filepath.Join(baseTmp, ".indirect-code")
	slotDir := filepath.Join(rootDir, "slots", "slot-a")
	ws := filepath.Join(baseTmp, "workspace")
	sessionID := "sess-folder-cite"
	brainDir := filepath.Join(rootDir, "brain", sessionID)
	scratchDir := filepath.Join(rootDir, "swarms", sessionID, "scratch")
	pdfCacheDir := filepath.Join(rootDir, "pdf_cache")
	outsideDir := filepath.Join(baseTmp, "outside")

	for _, d := range []string{
		slotDir,
		filepath.Join(ws, "src", "components"),
		filepath.Join(ws, ".git", "hooks"),
		filepath.Join(ws, ".indirect"),
		filepath.Join(brainDir, "reports"),
		filepath.Join(scratchDir, "artifacts"),
		filepath.Join(pdfCacheDir, "doc123"),
		outsideDir,
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	writeFile := func(p string, content string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(filepath.Join(ws, "src", "components", "Button.tsx"), "export const Button = () => null;\n")
	writeFile(filepath.Join(brainDir, "notes.md"), "# Brain notes\n")
	writeFile(filepath.Join(brainDir, "reports", "summary.md"), "# Report\n")
	writeFile(filepath.Join(brainDir, ".env"), "SECRET=nope\n")
	writeFile(filepath.Join(brainDir, "mcp_secrets.json"), "{}\n")
	writeFile(filepath.Join(scratchDir, "artifacts", "plan.md"), "# Swarm plan\n")
	writeFile(filepath.Join(pdfCacheDir, "doc123", "index.md"), "# PDF index\n")
	writeFile(filepath.Join(slotDir, "config.json"), `{"apiKey":"topsecret"}`)
	writeFile(filepath.Join(outsideDir, "secret.txt"), "outside")

	symlinksSupported := false
	if err := os.Symlink(slotDir, filepath.Join(brainDir, "escape_slot")); err == nil {
		symlinksSupported = true
	}

	store := newDiskStore(slotDir)
	if err := store.saveSessionSync(&SessionRecord{
		ID:      sessionID,
		CWD:     ws,
		Title:   "Folder Citation Test",
		Status:  "idle",
		Options: SessionOptions{Mode: "agentic", Access: "auto"},
		Skills:  map[string]skills.SessionSkill{"swarm": {Priority: 1, Active: true}},
	}); err != nil {
		t.Fatal(err)
	}

	cfgCell := &configCell{}
	cfgCell.store(&DaemonConfig{HostID: "test-host"})
	wsAct := newWSActor()
	srv := newWSServer(slotDir, cfgCell, nil, nil, nil, nil, wsAct)
	defer srv.waitForLanes()

	callWS := func(req map[string]any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		srv.dispatch(raw)
		select {
		case ev := <-wsAct.outbound:
			return ev.(map[string]any)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for response to %v", req["type"])
			return nil
		}
	}

	canonWS, _ := plugins.EvalPath(ws)
	canonBrain, _ := plugins.EvalPath(brainDir)
	canonScratch, _ := plugins.EvalPath(scratchDir)
	canonPDF, _ := plugins.EvalPath(pdfCacheDir)

	// 1. get_session_file on directories returns kind:"directory", isDir:true, error:""!
	dirCases := []struct {
		name        string
		rawPath     string
		wantPath    string
		wantRelPath string
		wantName    string
	}{
		{"ws_subdir", "src/components", filepath.Join(canonWS, "src", "components"), "src/components", "components"},
		{"ws_root", ".", canonWS, "", filepath.Base(canonWS)},
		{"brain_root", "$BRAIN_DIR", canonBrain, "$BRAIN_DIR", filepath.Base(canonBrain)},
		{"brain_sub", "$BRAIN_DIR/reports", filepath.Join(canonBrain, "reports"), "$BRAIN_DIR/reports", "reports"},
		{"scratch_root", "$SWARM_SCRATCH", canonScratch, "$SWARM_SCRATCH", filepath.Base(canonScratch)},
		{"scratch_sub", "$SWARM_SCRATCH/artifacts", filepath.Join(canonScratch, "artifacts"), "$SWARM_SCRATCH/artifacts", "artifacts"},
	}
	for _, tc := range dirCases {
		t.Run("get_session_file_dir_"+tc.name, func(t *testing.T) {
			ev := callWS(map[string]any{
				"type":      "get_session_file",
				"requestId": "dir-" + tc.name,
				"sessionId": sessionID,
				"path":      tc.rawPath,
			})
			if ev["type"] != "session_file_data" || ev["error"] != "" {
				t.Fatalf("expected directory success for %q, got %+v", tc.rawPath, ev)
			}
			if ev["kind"] != "directory" || ev["isDir"] != true {
				t.Fatalf("expected kind=directory isDir=true for %q, got %+v", tc.rawPath, ev)
			}
			if ev["path"] != tc.wantPath || ev["relPath"] != tc.wantRelPath || ev["name"] != tc.wantName {
				t.Fatalf("unexpected dir metadata for %q: got path=%v relPath=%v name=%v; want path=%q relPath=%q name=%q",
					tc.rawPath, ev["path"], ev["relPath"], ev["name"], tc.wantPath, tc.wantRelPath, tc.wantName)
			}
		})
	}

	// 2. get_session_file_range on directories returns status:400, isDir:true, error:"path is a directory", path, relPath!
	rangeDir := callWS(map[string]any{
		"type":      "get_session_file_range",
		"requestId": "rng-dir-src",
		"sessionId": sessionID,
		"path":      "src/components",
		"headOnly":  true,
	})
	if rangeDir["type"] != "session_file_range_head" || rangeDir["status"] != 400 || rangeDir["isDir"] != true ||
		rangeDir["error"] != "path is a directory" || rangeDir["path"] != filepath.Join(canonWS, "src", "components") ||
		rangeDir["relPath"] != "src/components" {
		t.Fatalf("unexpected get_session_file_range dir response: %+v", rangeDir)
	}

	rangeBrainDir := callWS(map[string]any{
		"type":      "get_session_file_range",
		"requestId": "rng-dir-brain",
		"sessionId": sessionID,
		"path":      "$BRAIN_DIR/reports",
	})
	if rangeBrainDir["status"] != 400 || rangeBrainDir["isDir"] != true ||
		rangeBrainDir["error"] != "path is a directory" || rangeBrainDir["relPath"] != "$BRAIN_DIR/reports" {
		t.Fatalf("unexpected get_session_file_range brain dir response: %+v", rangeBrainDir)
	}

	// 3. browse_project_files on $BRAIN_DIR and $BRAIN_DIR/reports (confined strictly to brainDir!).
	evBrain := callWS(map[string]any{
		"type":       "browse_project_files",
		"requestId":  "browse-brain-root",
		"sessionId":  sessionID,
		"path":       "$BRAIN_DIR",
		"showHidden": true,
	})
	if evBrain["type"] != "project_files" || evBrain["error"] != "" {
		t.Fatalf("browse $BRAIN_DIR failed: %+v", evBrain)
	}
	if evBrain["root"] != canonBrain || evBrain["path"] != canonBrain || evBrain["rootName"] != "$BRAIN_DIR" || evBrain["relPath"] != "$BRAIN_DIR" || evBrain["parent"] != "" {
		t.Fatalf("unexpected $BRAIN_DIR browse metadata: %+v", evBrain)
	}
	brainEntries := map[string]projectFileEntry{}
	for _, e := range evBrain["entries"].([]projectFileEntry) {
		brainEntries[e.Name] = e
	}
	if notes, ok := brainEntries["notes.md"]; !ok || notes.Protected || notes.RelPath != "$BRAIN_DIR/notes.md" {
		t.Fatalf("expected unprotected notes.md with $BRAIN_DIR/notes.md relPath, got %+v", notes)
	}
	if rep, ok := brainEntries["reports"]; !ok || !rep.IsDir || rep.Protected || rep.RelPath != "$BRAIN_DIR/reports" {
		t.Fatalf("expected unprotected reports dir, got %+v", rep)
	}
	if envEntry, ok := brainEntries[".env"]; !ok || !envEntry.Protected {
		t.Fatalf(".env inside $BRAIN_DIR must remain Protected=true: %+v", envEntry)
	}
	if secEntry, ok := brainEntries["mcp_secrets.json"]; !ok || !secEntry.Protected {
		t.Fatalf("mcp_secrets.json inside $BRAIN_DIR must remain Protected=true: %+v", secEntry)
	}
	if symlinksSupported {
		if _, leaked := brainEntries["escape_slot"]; leaked {
			t.Fatal("symlink escaping $BRAIN_DIR into slot dir must be omitted from listing")
		}
	}

	// Subdirectory inside $BRAIN_DIR -> parent stays within $BRAIN_DIR and relPath is prefixed.
	evBrainSub := callWS(map[string]any{
		"type":      "browse_project_files",
		"requestId": "browse-brain-sub",
		"sessionId": sessionID,
		"path":      "$BRAIN_DIR/reports",
	})
	if evBrainSub["error"] != "" || evBrainSub["root"] != canonBrain || evBrainSub["relPath"] != "$BRAIN_DIR/reports" || evBrainSub["parent"] != canonBrain {
		t.Fatalf("unexpected $BRAIN_DIR/reports listing: %+v", evBrainSub)
	}

	// Clicking a file from the $BRAIN_DIR/reports listing opens cleanly via get_session_file!
	subEntries := evBrainSub["entries"].([]projectFileEntry)
	if len(subEntries) != 1 || subEntries[0].RelPath != "$BRAIN_DIR/reports/summary.md" {
		t.Fatalf("unexpected $BRAIN_DIR/reports entries: %+v", subEntries)
	}
	evSummary := callWS(map[string]any{
		"type":      "get_session_file",
		"requestId": "open-brain-summary",
		"sessionId": sessionID,
		"path":      subEntries[0].RelPath,
	})
	if evSummary["error"] != "" || evSummary["text"] != "# Report\n" {
		t.Fatalf("expected to open listed brain file via relPath, got %+v", evSummary)
	}

	// 4. browse_project_files on $SWARM_SCRATCH/artifacts and pdf_cache/doc123.
	evScratch := callWS(map[string]any{
		"type":      "browse_project_files",
		"requestId": "browse-scratch-sub",
		"sessionId": sessionID,
		"path":      "$SWARM_SCRATCH/artifacts",
	})
	if evScratch["error"] != "" || evScratch["root"] != canonScratch || evScratch["rootName"] != "$SWARM_SCRATCH" || evScratch["relPath"] != "$SWARM_SCRATCH/artifacts" {
		t.Fatalf("unexpected $SWARM_SCRATCH/artifacts listing: %+v", evScratch)
	}
	evPDF := callWS(map[string]any{
		"type":      "browse_project_files",
		"requestId": "browse-pdf-cache",
		"sessionId": sessionID,
		"path":      filepath.Join(pdfCacheDir, "doc123"),
	})
	if evPDF["error"] != "" || evPDF["root"] != canonPDF || evPDF["rootName"] != "pdf_cache" {
		t.Fatalf("unexpected pdf_cache listing: %+v", evPDF)
	}

	// 5. Escape attempts from $BRAIN_DIR / $SWARM_SCRATCH / slot dir MUST be rejected!
	for _, bad := range []string{
		"$BRAIN_DIR/..",
		"$BRAIN_DIR/../../slots/slot-a",
		"$SWARM_SCRATCH/..",
		slotDir,
		outsideDir,
	} {
		evBad := callWS(map[string]any{
			"type":      "browse_project_files",
			"requestId": "browse-bad-" + filepath.Base(bad),
			"sessionId": sessionID,
			"path":      bad,
		})
		if errStr, _ := evBad["error"].(string); errStr == "" {
			t.Fatalf("expected browse rejection for escape path %q, got success: %+v", bad, evBad)
		}
	}
}

func TestBrowseProjectFilesWorkspaceFileURLAndPDFCacheConfinement(t *testing.T) {
	t.Parallel()
	baseTmp := t.TempDir()
	rootDir := filepath.Join(baseTmp, ".indirect-code")
	slotDir := filepath.Join(rootDir, "slots", "slot-a")
	ws := filepath.Join(baseTmp, "workspace")
	sessionID := "sess-browse-url-pdf"
	pdfCacheDir := filepath.Join(rootDir, "pdf_cache")
	outsideDir := filepath.Join(baseTmp, "outside")

	for _, d := range []string{
		slotDir,
		filepath.Join(ws, "src", "components"),
		filepath.Join(pdfCacheDir, "doc123", "images"),
		outsideDir,
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, "src", "components", "Card.tsx"), []byte("export const Card = () => null;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pdfCacheDir, "doc123", "index.md"), []byte("# PDF Index\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pdfCacheDir, "doc123", "images", "p001.png"), []byte("png-stub"), 0o600); err != nil {
		t.Fatal(err)
	}

	store := newDiskStore(slotDir)
	if err := store.saveSessionSync(&SessionRecord{
		ID:      sessionID,
		CWD:     ws,
		Title:   "Browse FileURL and PDFCache Test",
		Status:  "idle",
		Options: SessionOptions{Mode: "agentic", Access: "auto"},
	}); err != nil {
		t.Fatal(err)
	}

	cfgCell := &configCell{}
	cfgCell.store(&DaemonConfig{HostID: "test-host"})
	wsAct := newWSActor()
	srv := newWSServer(slotDir, cfgCell, nil, nil, nil, nil, wsAct)
	defer srv.waitForLanes()

	callWS := func(req map[string]any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		srv.dispatch(raw)
		select {
		case ev := <-wsAct.outbound:
			return ev.(map[string]any)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for response to %v", req["type"])
			return nil
		}
	}

	toFileURL := func(p string) string {
		slash := filepath.ToSlash(p)
		if strings.HasPrefix(slash, "/") {
			return "file://" + strings.ReplaceAll(url.PathEscape(slash), "%2F", "/")
		}
		return "file:///" + strings.ReplaceAll(strings.ReplaceAll(url.PathEscape(slash), "%2F", "/"), "%3A", ":")
	}

	canonWS, _ := plugins.EvalPath(ws)
	canonPDF, _ := plugins.EvalPath(pdfCacheDir)
	canonDocDir := filepath.Join(canonPDF, "doc123")
	canonImagesDir := filepath.Join(canonDocDir, "images")

	// (a) Browsing a workspace folder via file:// URL (with and without #fragment and ?query).
	compDir := filepath.Join(ws, "src", "components")
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"file_url", toFileURL(compDir)},
		{"file_url_fragment", toFileURL(compDir) + "#L10-L20"},
		{"file_url_query_fragment", toFileURL(compDir) + "?view=tree#section"},
		{"rel_fragment", "src/components#L5"},
	} {
		t.Run("workspace_"+tc.name, func(t *testing.T) {
			ev := callWS(map[string]any{
				"type":      "browse_project_files",
				"requestId": "browse-ws-" + tc.name,
				"sessionId": sessionID,
				"path":      tc.raw,
			})
			if ev["type"] != "project_files" || ev["error"] != "" {
				t.Fatalf("browse workspace %q failed: %+v", tc.raw, ev)
			}
			if ev["root"] != canonWS || ev["path"] != filepath.Join(canonWS, "src", "components") || ev["relPath"] != "src/components" {
				t.Fatalf("unexpected workspace browse metadata for %q: %+v", tc.raw, ev)
			}
			entries := ev["entries"].([]projectFileEntry)
			if len(entries) != 1 || entries[0].Name != "Card.tsx" || entries[0].RelPath != "src/components/Card.tsx" {
				t.Fatalf("unexpected workspace entries for %q: %+v", tc.raw, entries)
			}
		})
	}

	// Workspace root as file:// URL lists workspace root cleanly.
	evWSRoot := callWS(map[string]any{
		"type":      "browse_project_files",
		"requestId": "browse-ws-root-url",
		"sessionId": sessionID,
		"path":      toFileURL(ws) + "#top",
	})
	if evWSRoot["error"] != "" || evWSRoot["path"] != canonWS || evWSRoot["relPath"] != "" || evWSRoot["parent"] != "" {
		t.Fatalf("unexpected workspace root file:// browse: %+v", evWSRoot)
	}

	// Escape via file:// URL outside workspace MUST be rejected.
	evBadURL := callWS(map[string]any{
		"type":      "browse_project_files",
		"requestId": "browse-outside-url",
		"sessionId": sessionID,
		"path":      toFileURL(outsideDir),
	})
	if errStr, _ := evBadURL["error"].(string); errStr == "" {
		t.Fatalf("expected outside file:// URL browse rejection, got %+v", evBadURL)
	}

	// (b) Browsing pdf_cache root: Parent == "", child entries have RelPath == "" and canonical Path.
	evPDFRoot := callWS(map[string]any{
		"type":      "browse_project_files",
		"requestId": "browse-pdf-root",
		"sessionId": sessionID,
		"path":      pdfCacheDir,
	})
	if evPDFRoot["error"] != "" || evPDFRoot["root"] != canonPDF || evPDFRoot["path"] != canonPDF || evPDFRoot["rootName"] != "pdf_cache" {
		t.Fatalf("unexpected pdf_cache root metadata: %+v", evPDFRoot)
	}
	if evPDFRoot["parent"] != "" {
		t.Fatalf("pdf_cache root Parent = %q, want empty string (confined to pdf_cache)", evPDFRoot["parent"])
	}
	rootEntries := evPDFRoot["entries"].([]projectFileEntry)
	if len(rootEntries) != 1 || rootEntries[0].Name != "doc123" || !rootEntries[0].IsDir {
		t.Fatalf("unexpected pdf_cache root entries: %+v", rootEntries)
	}
	if rootEntries[0].RelPath != "" {
		t.Fatalf("pdf_cache root child entry RelPath = %q, want empty so frontend uses canonical Path", rootEntries[0].RelPath)
	}
	if rootEntries[0].Path != canonDocDir {
		t.Fatalf("pdf_cache root child entry Path = %q, want %q", rootEntries[0].Path, canonDocDir)
	}

	// Browsing child subdir inside pdf_cache using entry.Path (as openEntry sends):
	// Parent == canonPDF, every child entry has RelPath == "" and canonical Path.
	evPDFDoc := callWS(map[string]any{
		"type":      "browse_project_files",
		"requestId": "browse-pdf-doc",
		"sessionId": sessionID,
		"path":      rootEntries[0].Path,
	})
	if evPDFDoc["error"] != "" || evPDFDoc["root"] != canonPDF || evPDFDoc["path"] != canonDocDir || evPDFDoc["parent"] != canonPDF {
		t.Fatalf("unexpected pdf_cache/doc123 listing: %+v", evPDFDoc)
	}
	docEntries := evPDFDoc["entries"].([]projectFileEntry)
	if len(docEntries) != 2 {
		t.Fatalf("expected 2 entries in pdf_cache/doc123, got %+v", docEntries)
	}
	byName := map[string]projectFileEntry{}
	for _, e := range docEntries {
		if e.RelPath != "" {
			t.Fatalf("pdf_cache/doc123 entry %q has non-empty RelPath %q, want empty", e.Name, e.RelPath)
		}
		byName[e.Name] = e
	}
	if byName["images"].Path != canonImagesDir || byName["index.md"].Path != filepath.Join(canonDocDir, "index.md") {
		t.Fatalf("unexpected canonical paths in pdf_cache/doc123: %+v", byName)
	}

	// Browsing nested grandchild subdir pdf_cache/doc123/images keeps Parent == canonDocDir (inside pdf_cache).
	evPDFImages := callWS(map[string]any{
		"type":      "browse_project_files",
		"requestId": "browse-pdf-images",
		"sessionId": sessionID,
		"path":      byName["images"].Path,
	})
	if evPDFImages["error"] != "" || evPDFImages["root"] != canonPDF || evPDFImages["path"] != canonImagesDir || evPDFImages["parent"] != canonDocDir {
		t.Fatalf("unexpected pdf_cache/doc123/images listing: %+v", evPDFImages)
	}
	imgEntries := evPDFImages["entries"].([]projectFileEntry)
	if len(imgEntries) != 1 || imgEntries[0].RelPath != "" || imgEntries[0].Path != filepath.Join(canonImagesDir, "p001.png") {
		t.Fatalf("unexpected pdf_cache/doc123/images entries: %+v", imgEntries)
	}

	// Opening a listed pdf_cache file via its canonical Path (since RelPath == "") succeeds!
	evOpenIdx := callWS(map[string]any{
		"type":      "get_session_file",
		"requestId": "open-pdf-index",
		"sessionId": sessionID,
		"path":      byName["index.md"].Path,
	})
	if evOpenIdx["error"] != "" || evOpenIdx["text"] != "# PDF Index\n" {
		t.Fatalf("expected get_session_file via canonical pdf_cache entry.Path to succeed, got %+v", evOpenIdx)
	}
}
