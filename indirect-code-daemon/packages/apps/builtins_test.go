package apps

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestPolicyRootsFullPC(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	appDir := filepath.Join(tmp, "apps", "files")
	filesDir := filepath.Join(appDir, "data", "files")
	p := NewAppPolicy(appDir, filesDir, tmp, AppCapabilities{
		FS: AppFsCapabilities{Mode: FsModeFullPC},
	}, nil)

	roots := p.Roots()
	if len(roots) < 2 {
		t.Fatalf("expected at least 2 roots in full-pc mode, got %+v", roots)
	}
	if filepath.Clean(roots[0].Path) != filepath.Clean(filesDir) || roots[0].Access != "read-write" {
		t.Fatalf("expected first root to be app filesDir %q (read-write), got %+v", filesDir, roots[0])
	}

	if runtime.GOOS == "windows" {
		foundDrive := false
		for _, r := range roots[1:] {
			if r.Path == "/" {
				t.Fatalf("unexpected POSIX root '/' on Windows in Roots(): %+v", roots)
			}
			if len(r.Path) == 3 && r.Path[1] == ':' && r.Path[2] == '\\' && r.Access == "read-write" {
				foundDrive = true
			}
		}
		if !foundDrive {
			t.Fatalf("expected at least one Windows drive root (e.g. C:\\) in Roots(), got %+v", roots)
		}
	} else {
		if roots[1].Path != "/" || roots[1].Access != "read-write" {
			t.Fatalf("expected POSIX root '/' (read-write), got %+v", roots[1])
		}
	}
}

func TestBuiltinAppsRegistryManifestAndSVG(t *testing.T) {
	t.Parallel()

	ids := BuiltinAppIDs()
	if len(ids) == 0 {
		t.Fatalf("expected at least one embedded built-in app")
	}
	if !IsBuiltinAppID("files") {
		t.Fatalf("expected 'files' to be a registered built-in app, got ids=%v", ids)
	}
	if IsBuiltinAppID("not-a-builtin-app") {
		t.Fatalf("expected unknown id not to be reported as built-in")
	}

	for _, id := range ids {
		files, hash1, err := LoadBuiltinFiles(id)
		if err != nil {
			t.Fatalf("LoadBuiltinFiles(%q): %v", id, err)
		}
		if len(hash1) != 24 {
			t.Fatalf("expected 24-hex build hash for %q, got %q", id, hash1)
		}
		_, hash2, err := LoadBuiltinFiles(id)
		if err != nil || hash1 != hash2 {
			t.Fatalf("expected deterministic build hash for %q: %q vs %q (err=%v)", id, hash1, hash2, err)
		}

		rawManifest, ok := files["manifest.json"]
		if !ok {
			t.Fatalf("built-in %q missing manifest.json", id)
		}
		var m AppManifest
		if err := json.Unmarshal(rawManifest, &m); err != nil {
			t.Fatalf("built-in %q invalid manifest JSON: %v", id, err)
		}
		if err := ValidateManifest(&m); err != nil {
			t.Fatalf("built-in %q manifest validation failed: %v", id, err)
		}
		if m.ID != id {
			t.Fatalf("built-in %q manifest.id = %q", id, m.ID)
		}

		rawIcon, ok := files["icon.svg"]
		if !ok {
			t.Fatalf("built-in %q missing icon.svg", id)
		}
		cleanSVG, err := ValidateAndSanitizeIconSVG(string(rawIcon))
		if err != nil {
			t.Fatalf("built-in %q icon.svg failed sanitization: %v", id, err)
		}
		if !strings.Contains(cleanSVG, `viewBox="0 0 128 128"`) {
			t.Fatalf("built-in %q sanitized icon missing viewBox", id)
		}

		feKey := "frontend/" + m.Frontend.Entry
		if len(files[feKey]) == 0 {
			t.Fatalf("built-in %q missing frontend entry %q", id, feKey)
		}
		if m.Backend.Mode != BackendNone {
			beKey := "backend/" + m.Backend.Entry
			if len(files[beKey]) == 0 {
				t.Fatalf("built-in %q missing backend entry %q", id, beKey)
			}
		}
	}
}

func TestBuiltinAppsMaterializeIdempotentRollbackAndDismissed(t *testing.T) {
	t.Parallel()

	slotDir := t.TempDir()
	store := NewStore(slotDir)

	_, expectedHash, err := LoadBuiltinFiles("files")
	if err != nil {
		t.Fatalf("LoadBuiltinFiles(files): %v", err)
	}

	sessionCalls := 0
	var gotSessionDir, gotSessionTitle string
	createSession := func(appDir, title string) (string, error) {
		sessionCalls++
		gotSessionDir = appDir
		gotSessionTitle = title
		return "sess-builtin-files", nil
	}

	created, err := EnsureBuiltinOnDisk(store, "files", createSession)
	if err != nil {
		t.Fatalf("EnsureBuiltinOnDisk(files): %v", err)
	}
	if !created {
		t.Fatalf("expected first EnsureBuiltinOnDisk to materialize files")
	}
	if sessionCalls != 1 || gotSessionTitle != "Files" || !strings.HasSuffix(filepath.ToSlash(gotSessionDir), "/apps/files") {
		t.Fatalf("unexpected createSession call: count=%d title=%q dir=%q", sessionCalls, gotSessionTitle, gotSessionDir)
	}

	rec, err := store.LoadApp("files")
	if err != nil {
		t.Fatalf("LoadApp(files): %v", err)
	}
	if rec.Phase != PhaseReady {
		t.Fatalf("expected PhaseReady, got %q", rec.Phase)
	}
	if rec.SessionID != "sess-builtin-files" {
		t.Fatalf("expected linked sessionId sess-builtin-files, got %q", rec.SessionID)
	}
	if rec.PendingApproval {
		t.Fatalf("expected built-in files app capabilities to be pre-granted (PendingApproval=false)")
	}
	if rec.GrantedCapabilities.FS.Mode != FsModeFullPC || !rec.GrantedCapabilities.AI || !rec.GrantedCapabilities.Storage {
		t.Fatalf("unexpected granted capabilities: %+v", rec.GrantedCapabilities)
	}
	if rec.BuildHash != expectedHash {
		t.Fatalf("buildHash mismatch: got %q want %q", rec.BuildHash, expectedHash)
	}
	if rec.BuildProgress == nil || rec.BuildProgress.Stage != BuildStageReady || rec.BuildProgress.Percent != 100 {
		t.Fatalf("unexpected BuildProgress: %+v", rec.BuildProgress)
	}
	if !rec.HasSnapshot {
		t.Fatalf("expected HasSnapshot=true for rollback support")
	}
	if rec.IconSvg == "" {
		t.Fatalf("expected non-empty sanitized IconSvg")
	}

	appDir, _ := store.AppDir("files")
	if _, err := os.Stat(filepath.Join(appDir, ".meta", "snapshots", "current", "manifest.json")); err != nil {
		t.Fatalf("expected current snapshot to exist: %v", err)
	}

	// Simulate user editing frontend/App.tsx — subsequent EnsureBuiltinOnDisk must NOT overwrite it.
	appTSXPath := filepath.Join(appDir, "frontend", "App.tsx")
	origTSX, err := os.ReadFile(appTSXPath)
	if err != nil {
		t.Fatalf("read materialized App.tsx: %v", err)
	}
	customTSX := []byte(`export default function App() { return <div>User Customized</div>; }`)
	if err := os.WriteFile(appTSXPath, customTSX, 0o600); err != nil {
		t.Fatalf("write custom App.tsx: %v", err)
	}

	createdAgain, err := EnsureBuiltinOnDisk(store, "files", createSession)
	if err != nil {
		t.Fatalf("second EnsureBuiltinOnDisk: %v", err)
	}
	if createdAgain {
		t.Fatalf("expected second EnsureBuiltinOnDisk to return created=false")
	}
	if sessionCalls != 1 {
		t.Fatalf("expected createSession not to be called again, count=%d", sessionCalls)
	}
	afterTSX, _ := os.ReadFile(appTSXPath)
	if string(afterTSX) != string(customTSX) {
		t.Fatalf("EnsureBuiltinOnDisk overwrote user modification")
	}

	// RollbackLastGood restores the pristine built-in files cleanly.
	if err := store.RollbackLastGood("files"); err != nil {
		t.Fatalf("RollbackLastGood(files): %v", err)
	}
	restoredTSX, _ := os.ReadFile(appTSXPath)
	if string(restoredTSX) != string(origTSX) {
		t.Fatalf("RollbackLastGood did not restore original built-in App.tsx")
	}

	// Dismissing + deleting keeps the built-in deleted on subsequent EnsureBuiltinOnDisk calls.
	if err := MarkBuiltinDismissed(store, "files"); err != nil {
		t.Fatalf("MarkBuiltinDismissed: %v", err)
	}
	if !IsBuiltinDismissed(store, "files") {
		t.Fatalf("expected IsBuiltinDismissed(files) == true")
	}
	if err := store.DeleteApp("files"); err != nil {
		t.Fatalf("DeleteApp(files): %v", err)
	}

	// .meta-builtins.json must not interfere with ListApps().
	listed, err := store.ListApps()
	if err != nil {
		t.Fatalf("ListApps after delete: %v", err)
	}
	if len(listed) != 0 {
		t.Fatalf("expected 0 apps after deleting files, got %d", len(listed))
	}

	createdDismissed, err := EnsureBuiltinOnDisk(store, "files", createSession)
	if err != nil {
		t.Fatalf("EnsureBuiltinOnDisk after dismiss: %v", err)
	}
	if createdDismissed {
		t.Fatalf("expected dismissed built-in not to re-materialize")
	}
	if _, err := os.Stat(appDir); !os.IsNotExist(err) {
		t.Fatalf("expected dismissed app dir to remain absent")
	}
}

func TestBuiltinFilesBackendExecution(t *testing.T) {
	t.Parallel()

	slotDir := t.TempDir()
	store := NewStore(slotDir)
	created, err := EnsureBuiltinOnDisk(store, "files", nil)
	if err != nil || !created {
		t.Fatalf("EnsureBuiltinOnDisk(files): created=%v err=%v", created, err)
	}
	rec, err := store.LoadApp("files")
	if err != nil {
		t.Fatalf("LoadApp(files): %v", err)
	}
	appDir, err := store.AppDir("files")
	if err != nil {
		t.Fatalf("AppDir(files): %v", err)
	}

	// Mock gateway AI completions endpoint so aiAnalyzeFolder is exercised end-to-end.
	aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"- Contains project documents and media.\n- Largest items are images and markdown notes.\n- Group media files into an assets folder.\n- Review and archive older scratch notes."}}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer aiSrv.Close()

	scratchRoot := t.TempDir()
	scratchJSON, _ := json.Marshal(scratchRoot)

	testJS := `
const ROOT = ` + string(scratchJSON) + `;
const assert = (cond, msg) => {
  if (!cond) throw new Error("ASSERTION FAILED: " + msg);
};

// 1. getOverview
const ov = await app.call("getOverview", {});
assert(typeof ov.separator === "string" && (ov.separator === "\\" || ov.separator === "/"), "valid separator");
assert(Array.isArray(ov.drives) && ov.drives.length >= 1, "at least one drive root");
assert(Array.isArray(ov.quickAccess), "quickAccess array");
assert(Array.isArray(ov.favorites), "favorites array");

// 2. createFolder + validation
const f1 = await app.call("createFolder", { parent: ROOT, name: "sub" });
assert(f1.ok && f1.name === "sub", "createFolder sub");

let badNameRejected = false;
try {
  await app.call("createFolder", { parent: ROOT, name: "../escape" });
} catch (_) { badNameRejected = true; }
assert(badNameRejected, "invalid folder name with separator rejected");

let dupFolderRejected = false;
try {
  await app.call("createFolder", { parent: ROOT, name: "sub" });
} catch (_) { dupFolderRejected = true; }
assert(dupFolderRejected, "duplicate folder rejected");

// 3. createFile (text, nested markdown, hidden dotfile, binary, and real 1x1 PNG)
const file1 = await app.call("createFile", { parent: ROOT, name: "hello.txt", content: "line 1\nline 2" });
assert(file1.ok && file1.name === "hello.txt", "createFile hello.txt");

const nested = await app.call("createFile", { parent: f1.path, name: "nested-note.md", content: "# Hello\nWorld" });
assert(nested.ok, "createFile nested-note.md");

await app.call("createFile", { parent: ROOT, name: ".hidden-dot", content: "secret" });
await app.call("createFile", { parent: ROOT, name: "blob.bin", content: "binary-placeholder" });

const sep = ov.separator;
const pngPath = ROOT.endsWith(sep) ? ROOT + "pixel.png" : ROOT + sep + "pixel.png";
await app.files.writeBase64(pngPath, "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=");

// 4. listDir (folders first, hidden toggle, breadcrumbs, stats)
const dir1 = await app.call("listDir", { path: ROOT, showHidden: false, sortBy: "name", sortDir: "asc" });
assert(dir1.entries.length === 4, "4 visible items (sub, blob.bin, hello.txt, pixel.png), got " + dir1.entries.length);
assert(dir1.entries[0].name === "sub" && dir1.entries[0].isDir === true, "folder grouped first");
assert(dir1.stats.folders === 1 && dir1.stats.files === 3 && dir1.stats.hiddenCount === 1, "accurate stats");
assert(Array.isArray(dir1.breadcrumbs) && dir1.breadcrumbs.length >= 1, "breadcrumbs populated");
assert(typeof dir1.parentPath === "string" && dir1.parentPath.length > 0, "parentPath populated");

const dirHidden = await app.call("listDir", { path: ROOT, showHidden: true, sortBy: "name", sortDir: "asc" });
assert(dirHidden.entries.some((e) => e.name === ".hidden-dot"), "hidden file shown when showHidden=true");

// 5. readPreview (text, image, binary) & saveFile
const txtPrev = await app.call("readPreview", { path: file1.path });
assert(txtPrev.kind === "text" && txtPrev.editable === true && txtPrev.lineCount === 2 && txtPrev.content === "line 1\nline 2", "text preview");

const saved = await app.call("saveFile", { path: file1.path, content: "updated line 1\nline 2\nline 3" });
assert(saved.ok && saved.size > 0, "saveFile ok");
const txtPrev2 = await app.call("readPreview", { path: file1.path });
assert(txtPrev2.content === "updated line 1\nline 2\nline 3" && txtPrev2.lineCount === 3, "saved content persisted");

const imgPrev = await app.call("readPreview", { path: pngPath });
assert(imgPrev.kind === "image" && imgPrev.dataUrl.startsWith("data:image/png;base64,"), "image preview dataUrl");

const binPrev = await app.call("readPreview", { path: ROOT + sep + "blob.bin" });
assert(binPrev.kind === "binary" && binPrev.editable === false, "binary preview fallback");

// 6. searchTree
const found = await app.call("searchTree", { root: ROOT, query: "nested", maxResults: 50 });
assert(found.matches.length === 1 && found.matches[0].name === "nested-note.md", "recursive searchTree found nested-note.md");
assert(found.matches[0].relativePath === "sub/nested-note.md", "searchTree relativePath");

// 7. renameItem
const ren = await app.call("renameItem", { from: file1.path, newName: "renamed.txt" });
assert(ren.ok && ren.name === "renamed.txt", "renameItem ok");

// 8. copyItems (collision-safe naming + recursive folder copy)
const cp1 = await app.call("copyItems", { paths: [ren.to], targetDir: ROOT });
assert(cp1.count === 1 && cp1.copied[0].name === "renamed (copy).txt", "first copy collision-safe name: " + cp1.copied[0].name);
const cp2 = await app.call("copyItems", { paths: [ren.to], targetDir: ROOT });
assert(cp2.count === 1 && cp2.copied[0].name === "renamed (copy 2).txt", "second copy collision-safe name: " + cp2.copied[0].name);

const cpDir = await app.call("copyItems", { paths: [f1.path], targetDir: ROOT });
assert(cpDir.count === 1 && cpDir.copied[0].name === "sub (copy)", "recursive folder copy name");
const cpDirList = await app.call("listDir", { path: cpDir.copied[0].to });
assert(cpDirList.entries.some((e) => e.name === "nested-note.md"), "copied folder preserved child file");

// 9. moveItems (+ refuse moving folder into itself)
let selfMoveBlocked = false;
try {
  await app.call("moveItems", { paths: [f1.path], targetDir: f1.path });
} catch (_) { selfMoveBlocked = true; }
assert(selfMoveBlocked, "move folder into itself blocked");

const mv = await app.call("moveItems", { paths: [cp1.copied[0].to], targetDir: f1.path });
assert(mv.count === 1, "moveItems succeeded");
const subAfterMove = await app.call("listDir", { path: f1.path });
assert(subAfterMove.entries.some((e) => e.name === "renamed (copy).txt"), "moved file arrived in sub");

// 10. togglePin + recent
const pin1 = await app.call("togglePin", { path: ROOT, label: "Scratch" });
assert(pin1.pinned === true && pin1.favorites.length === 1, "togglePin pinned");
const ov2 = await app.call("getOverview", {});
assert(ov2.favorites.length === 1 && ov2.recent.length >= 1, "overview reflects favorite and recent");
const pin2 = await app.call("togglePin", { path: ROOT });
assert(pin2.pinned === false && pin2.favorites.length === 0, "togglePin unpinned");

// 11. aiAnalyzeFolder
const aiRes = await app.call("aiAnalyzeFolder", { path: ROOT });
assert(typeof aiRes.summary === "string" && aiRes.summary.includes("- "), "aiAnalyzeFolder returned bullet summary");

// 12. deleteItems
const del = await app.call("deleteItems", { paths: [cp2.copied[0].to, cpDir.copied[0].to] });
assert(del.count === 2, "deleteItems deleted 2 items");
assert(!(await app.files.exists(cp2.copied[0].to)), "deleted file removed");
assert(!(await app.files.exists(cpDir.copied[0].to)), "deleted folder removed");

console.log("FILES_BUILTIN_BACKEND_ALL_OK");
`

	res, err := TestAppBackend(context.Background(), TestBackendConfig{
		AppID:               "files",
		AppDir:              appDir,
		Manifest:            rec.Manifest,
		GrantedCapabilities: rec.GrantedCapabilities,
		GatewayBaseURL:      aiSrv.URL,
		GatewayToken:        "test-token",
		DefaultAIModel:      "test-model",
		TestCode:            testJS,
	})
	if err != nil {
		t.Fatalf("TestAppBackend transport error: %v", err)
	}
	if !res.OK {
		t.Fatalf("TestAppBackend(files) failed: err=%s\noutput=%s", res.Error, res.Output)
	}
	if !strings.Contains(res.Output, "FILES_BUILTIN_BACKEND_ALL_OK") {
		t.Fatalf("expected completion marker in output, got: %q", res.Output)
	}

	wantMethods := []string{
		"aiAnalyzeFolder",
		"copyItems",
		"createFile",
		"createFolder",
		"deleteItems",
		"getOverview",
		"listDir",
		"moveItems",
		"readPreview",
		"renameItem",
		"saveFile",
		"searchTree",
		"togglePin",
	}
	methodSet := make(map[string]bool, len(res.Methods))
	for _, m := range res.Methods {
		methodSet[m] = true
	}
	for _, want := range wantMethods {
		if !methodSet[want] {
			t.Fatalf("expected RPC method %q in registered methods %v", want, res.Methods)
		}
	}
}

func TestBuiltinTerminalBackendExecution(t *testing.T) {
	t.Parallel()

	slotDir := t.TempDir()
	store := NewStore(slotDir)
	created, err := EnsureBuiltinOnDisk(store, "terminal", nil)
	if err != nil || !created {
		t.Fatalf("EnsureBuiltinOnDisk(terminal): created=%v err=%v", created, err)
	}
	rec, err := store.LoadApp("terminal")
	if err != nil {
		t.Fatalf("LoadApp(terminal): %v", err)
	}
	appDir, err := store.AppDir("terminal")
	if err != nil {
		t.Fatalf("AppDir(terminal): %v", err)
	}

	scratchRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(scratchRoot, "alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratchRoot, "hello.txt"), []byte("hello from terminal\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scratchJSON, _ := json.Marshal(scratchRoot)

	testJS := `
const ROOT = ` + string(scratchJSON) + `;
const assert = (cond, msg) => {
  if (!cond) throw new Error("ASSERTION FAILED: " + msg);
};

// 1. getState seeds default tab and snippets
const st = await app.call("getState", {});
assert(Array.isArray(st.tabs) && st.tabs.length >= 1, "at least one default tab");
assert(Array.isArray(st.snippets) && st.snippets.length >= 5, "seeded starter snippets");

// 2. createTab in scratchRoot
const createdTab = await app.call("createTab", { cwd: ROOT, title: "Scratch" });
const tabId = createdTab.tab ? createdTab.tab.id : createdTab.id;
assert(Boolean(tabId), "createTab returned id");

// 3. exec real shell commands + cd persistence
const r1 = await app.call("exec", { tabId, cmd: "cat hello.txt", cwd: ROOT });
assert(r1.exitCode === 0 && String(r1.stdout || "").includes("hello from terminal"), "cat hello.txt output: " + JSON.stringify(r1));

const r2 = await app.call("exec", { tabId, cmd: "cd alpha && pwd", cwd: ROOT });
assert(r2.exitCode === 0 && String(r2.cwd || "").toLowerCase().includes("alpha"), "cd alpha updated cwd: " + JSON.stringify(r2));

// 4. complete commands & files
const c1 = await app.call("complete", { cwd: ROOT, line: "cat he" });
const c1List = Array.isArray(c1) ? c1 : (c1.candidates || c1.matches || []);
assert(c1List.some((x) => String(x).includes("hello.txt")), "complete found hello.txt: " + JSON.stringify(c1));

const c2 = await app.call("complete", { cwd: ROOT, line: "git sta" });
const c2List = Array.isArray(c2) ? c2 : (c2.candidates || c2.matches || []);
assert(c2List.some((x) => String(x).includes("status")), "complete found git status: " + JSON.stringify(c2));

// 5. saveSnippet & deleteSnippet
const sn = await app.call("saveSnippet", { title: "Check pwd", cmd: "pwd" });
const snId = sn.snippet ? sn.snippet.id : sn.id;
assert(Boolean(snId), "saveSnippet returned id");
await app.call("deleteSnippet", { id: snId });

console.log("TERMINAL_BUILTIN_BACKEND_ALL_OK");
`

	res, err := TestAppBackend(context.Background(), TestBackendConfig{
		AppID:               "terminal",
		AppDir:              appDir,
		Manifest:            rec.Manifest,
		GrantedCapabilities: rec.GrantedCapabilities,
		TestCode:            testJS,
	})
	if err != nil {
		t.Fatalf("TestAppBackend(terminal) error: %v", err)
	}
	if !res.OK {
		t.Fatalf("TestAppBackend(terminal) failed: err=%s\noutput=%s", res.Error, res.Output)
	}
	if !strings.Contains(res.Output, "TERMINAL_BUILTIN_BACKEND_ALL_OK") {
		t.Fatalf("expected completion marker in output, got: %q", res.Output)
	}
}

func TestBuiltinTerminal_NativeCwdLargeOutputQuotingAndConcurrency(t *testing.T) {
	t.Parallel()

	slotDir := t.TempDir()
	store := NewStore(slotDir)
	created, err := EnsureBuiltinOnDisk(store, "terminal", nil)
	if err != nil || !created {
		t.Fatalf("EnsureBuiltinOnDisk(terminal): created=%v err=%v", created, err)
	}
	rec, err := store.LoadApp("terminal")
	if err != nil {
		t.Fatalf("LoadApp(terminal): %v", err)
	}
	appDir, err := store.AppDir("terminal")
	if err != nil {
		t.Fatalf("AppDir(terminal): %v", err)
	}

	scratchRoot := t.TempDir()
	subDir := filepath.Join(scratchRoot, "sub-dir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Create files with spaces and shell metacharacters (valid on both POSIX & Windows).
	for _, fname := range []string{"my file.txt", "evil$(id);test.txt", "nested.txt"} {
		target := filepath.Join(scratchRoot, fname)
		if fname == "nested.txt" {
			target = filepath.Join(subDir, fname)
		}
		if err := os.WriteFile(target, []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	scratchJSON, _ := json.Marshal(scratchRoot)

	testJS := `
const ROOT = ` + string(scratchJSON) + `;
const assert = (cond, msg) => {
  if (!cond) throw new Error("ASSERTION FAILED: " + msg);
};

// 1. Concurrent getState calls must NEVER duplicate starter snippets or default tab (P2-2).
const [st1, st2, st3] = await Promise.all([
  app.call("getState", {}),
  app.call("getState", {}),
  app.call("getState", {}),
]);
assert(st1.tabs.length === 1 && st2.tabs.length === 1 && st3.tabs.length === 1,
  "concurrent getState duplicated tabs: " + [st1.tabs.length, st2.tabs.length, st3.tabs.length].join(","));
assert(st1.snippets.length === 6 && st2.snippets.length === 6 && st3.snippets.length === 6,
  "concurrent getState duplicated snippets: " + [st1.snippets.length, st2.snippets.length, st3.snippets.length].join(","));

// 2. Native opShellRun cwd works even with >512KB stdout truncation AND CRLF commands (P1-3).
const tabRes = await app.call("createTab", { cwd: ROOT, title: "LargeOut" });
const tabId = tabRes.tab.id;
const bigCmd = "awk 'BEGIN { s = sprintf(\"%01024d\", 0); for (i = 0; i < 600; i++) print s }'\r\ncd sub-dir\r\n";
const rBig = await app.call("exec", { tabId, cmd: bigCmd, cwd: ROOT });
assert(rBig.exitCode === 0, "large output + cd exitCode=" + rBig.exitCode + " stderr=" + rBig.stderr);
assert(String(rBig.stdout || "").includes("(output truncated)"), "expected >512KB stdout truncation marker");
assert(String(rBig.cwd || "").toLowerCase().includes("sub-dir"), "expected native cwd to update to sub-dir even after >512KB output: " + JSON.stringify(rBig.cwd));

// 3. Closing tab mid-exec or running with a deleted tabId does not lose stdout/history (P2-2).
await app.call("closeTab", { tabId });
const rClosed = await app.call("exec", { tabId, cmd: "echo survived", cwd: ROOT });
assert(rClosed.exitCode === 0 && String(rClosed.stdout || "").includes("survived"), "exec survived closed tab");

// 4. complete quotes metacharacters & whitespace, and handles quoted partial paths (P1-3).
const cMeta = await app.call("complete", { cwd: ROOT, line: "cat evil" });
assert(cMeta.candidates.length === 1 && cMeta.candidates[0] === "'evil$(id);test.txt'",
  "expected single-quoted metacharacter candidate, got: " + JSON.stringify(cMeta.candidates));

const cSpace = await app.call("complete", { cwd: ROOT, line: "cat my" });
assert(cSpace.candidates.length === 1 && cSpace.candidates[0] === "'my file.txt'",
  "expected quoted whitespace candidate, got: " + JSON.stringify(cSpace.candidates));

const cQuoted = await app.call("complete", { cwd: ROOT, line: 'cat "my f' });
assert(cQuoted.candidates.length === 1 && cQuoted.candidates[0] === '"my file.txt"',
  "expected double-quoted partial candidate, got: " + JSON.stringify(cQuoted.candidates));

// 5. aiSuggest rethrows unconfigured AI cleanly instead of swallowing into fallback (P2-2).
let aiErrMsg = "";
try {
  await app.call("aiSuggest", { prompt: "list files", cwd: ROOT });
} catch (e) {
  aiErrMsg = String((e && e.message) || e);
}
assert(aiErrMsg.toLowerCase().includes("not configured"), "expected clean unconfigured AI error, got: " + aiErrMsg);

console.log("TERMINAL_AUDIT_REGRESSIONS_OK");
`

	res, err := TestAppBackend(context.Background(), TestBackendConfig{
		AppID:               "terminal",
		AppDir:              appDir,
		Manifest:            rec.Manifest,
		GrantedCapabilities: rec.GrantedCapabilities,
		TestCode:            testJS,
	})
	if err != nil {
		t.Fatalf("TestAppBackend transport error: %v", err)
	}
	if !res.OK {
		t.Fatalf("TestAppBackend failed: err=%s\noutput=%s", res.Error, res.Output)
	}
	if !strings.Contains(res.Output, "TERMINAL_AUDIT_REGRESSIONS_OK") {
		t.Fatalf("missing completion marker in output: %q", res.Output)
	}
}

func TestBuiltinMaterialize_PurgesSessionOnFailureAndCommitsManifestLast(t *testing.T) {
	t.Parallel()

	slotDir := t.TempDir()
	store := NewStore(slotDir)
	appDir, err := store.AppDir("files")
	if err != nil {
		t.Fatal(err)
	}

	// Place a directory at manifest.json's final path AFTER createSession runs so
	// durable.Write(manifestPath, ...) fails after session creation, verifying:
	// 1) purgeSession is called for the created session (zero orphaned app_builder sessions),
	// 2) manifest.json was written LAST (state.json and snapshots were already staged before it).
	var purgedIDs []string
	var sawStateBeforeManifest bool
	createSession := func(dir, title string) (string, error) {
		// Pre-create a blocker directory at manifest.json so final commit fails.
		if err := os.MkdirAll(filepath.Join(dir, "manifest.json"), 0o700); err != nil {
			return "", err
		}
		return "sess-orphan-check", nil
	}
	purgeSession := func(sid string) {
		if _, err := os.Stat(filepath.Join(appDir, ".meta", "state.json")); err == nil {
			sawStateBeforeManifest = true
		}
		purgedIDs = append(purgedIDs, sid)
	}

	created, err := EnsureBuiltinOnDisk(store, "files", createSession, purgeSession)
	if err == nil || created {
		t.Fatalf("expected EnsureBuiltinOnDisk to fail when manifest.json target is blocked, created=%v err=%v", created, err)
	}
	if len(purgedIDs) != 1 || purgedIDs[0] != "sess-orphan-check" {
		t.Fatalf("expected purgeSession called with sess-orphan-check, got %v", purgedIDs)
	}
	if !sawStateBeforeManifest {
		t.Fatalf("expected .meta/state.json to be written before manifest.json final commit")
	}
}
