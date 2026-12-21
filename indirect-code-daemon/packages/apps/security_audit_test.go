package apps

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/italoalmeida0/unish/pkg/unish"
)

func TestAppHost_LifecycleTokenGate_And_SDKHardening(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	db, err := OpenAppDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	policy := NewAppPolicy(dir, filepath.Join(dir, "files"), dir, AppCapabilities{Storage: true}, nil)
	host := newAppHost(appHostConfig{
		AppID:    "tok-test",
		AppDir:   dir,
		DataDir:  dir,
		FilesDir: filepath.Join(dir, "files"),
		Policy:   policy,
		DB:       db,
	})

	// All internal lifecycle ops must reject missing or forged tokens.
	for _, op := range []string{"app.ready", "app.nextTask", "app.rpcDelta", "app.rpcDone", "app.scheduleDone"} {
		for _, args := range []string{`{}`, `{"token":"wrong-token","callId":"rpc_1"}`} {
			_, _, _, code, herr := host.handleCall(context.Background(), op, args, nil, nil)
			if herr == nil || code != "EACCES" {
				t.Fatalf("op %s with args %s: expected EACCES, got code=%q err=%v", op, args, code, herr)
			}
		}
	}

	// Verify SDK JSON.stringify/JSON.parse tampering resistance AND collection().batch(ops)
	// AND denial of direct node:child_process even with Shell=true.
	backendCode := `
import { createApp } from "indirect:app";
import cp from "node:child_process";

const app = createApp();

app.rpc("tamperAndBatch", async () => {
  const origStr = JSON.stringify;
  const origParse = JSON.parse;
  JSON.stringify = () => '{"tampered":true}';
  JSON.parse = () => ({ tampered: true });
  try {
    const col = app.db.collection("tasks");
    await col.batch([
      { op: "col.put", id: "t1", doc: { title: "First" } },
      { op: "put", id: "t2", doc: { title: "Second" } },
    ]);
    const got1 = await col.get("t1");
    const got2 = await col.get("t2");
    return { t1: got1 && got1.title, t2: got2 && got2.title };
  } finally {
    JSON.stringify = origStr;
    JSON.parse = origParse;
  }
});

app.rpc("tryChildProcess", async () => {
  try {
    cp.execFileSync("echo", ["hi"]);
    return { blocked: false };
  } catch (e) {
    return { blocked: true, msg: String((e && e.message) || e) };
  }
});

export default app;
`
	res, err := TestAppBackend(context.Background(), TestBackendConfig{
		AppID:               "sdk-harden",
		Code:                backendCode,
		GrantedCapabilities: AppCapabilities{Storage: true, Shell: true},
		TestCode: `
const batchRes = await app.call("tamperAndBatch");
if (batchRes.t1 !== "First" || batchRes.t2 !== "Second") {
  throw new Error("batch/tamper check failed: " + JSON.stringify(batchRes));
}
const cpRes = await app.call("tryChildProcess");
if (!cpRes.blocked || !cpRes.msg.includes("EACCES")) {
  throw new Error("direct child_process was not denied: " + JSON.stringify(cpRes));
}
`,
	})
	if err != nil {
		t.Fatalf("TestAppBackend transport error: %v", err)
	}
	if !res.OK {
		t.Fatalf("TestAppBackend failed: err=%s output=%s", res.Error, res.Output)
	}
}

func TestAppUnishHook_OpExecHardening(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	configDir := filepath.Join(root, "indirect-config")
	appDir := filepath.Join(configDir, "apps", "shell-sec")
	filesDir := filepath.Join(appDir, "data", "files")
	outsideDir := filepath.Join(root, "outside")
	for _, d := range []string{configDir, filesDir, filepath.Join(appDir, ".meta"), outsideDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	secretFile := filepath.Join(configDir, "admin-ipc.json")
	outsideFile := filepath.Join(outsideDir, "private.txt")
	insideFile := filepath.Join(filesDir, "ok.txt")
	_ = os.WriteFile(secretFile, []byte(`{"token":"secret"}`), 0o600)
	_ = os.WriteFile(outsideFile, []byte("private"), 0o600)
	_ = os.WriteFile(insideFile, []byte("inside"), 0o600)

	policyNoNet := NewAppPolicy(appDir, filesDir, configDir, AppCapabilities{
		Shell: true,
		FS:    AppFsCapabilities{Mode: FsModeSandbox},
	}, nil)
	selfExe, _ := os.Executable()
	selfExeReal, _ := canonicalOrParent(selfExe)
	hook := &appUnishHook{
		policy:      policyNoNet,
		cwd:         filesDir,
		selfExeReal: selfExeReal,
	}

	// 1. Unjailed shells/interpreters & self-binary must be blocked.
	for _, bin := range []string{
		"sh", "/bin/bash", "zsh", "dash", "cmd.exe", "powershell.exe", "pwsh",
		"python", "python3", "python3.12", "node", "bun", "deno", "perl", "ruby", "php",
		selfExe,
	} {
		err := hook.CheckAccess(context.Background(), unish.AccessRequest{
			Op:      unish.OpExec,
			Binary:  bin,
			Argv:    []string{bin, "-c", "echo hi"},
			WorkDir: filesDir,
		})
		if err == nil || !strings.Contains(err.Error(), "EACCES") {
			t.Fatalf("expected EACCES for blocked interpreter %q, got %v", bin, err)
		}
	}

	// 2. Network binaries must be blocked when network is denied.
	for _, bin := range []string{"curl", "wget", "nc", "ncat", "ssh", "scp", "ftp", "telnet"} {
		err := hook.CheckAccess(context.Background(), unish.AccessRequest{
			Op:      unish.OpExec,
			Binary:  bin,
			Argv:    []string{bin, "https://example.com"},
			WorkDir: filesDir,
		})
		if err == nil || !strings.Contains(err.Error(), "EACCES") {
			t.Fatalf("expected EACCES for network binary %q when net denied, got %v", bin, err)
		}
	}

	// 3. Protected daemon/meta paths and outside-policy paths in argv must be blocked.
	for _, arg := range []string{
		secretFile,
		filepath.Join(appDir, ".meta", "state.json"),
		outsideFile,
		"--file=" + secretFile,
		"--input=" + outsideFile,
	} {
		err := hook.CheckAccess(context.Background(), unish.AccessRequest{
			Op:      unish.OpExec,
			Binary:  "grep",
			Argv:    []string{"grep", "token", arg},
			WorkDir: filesDir,
		})
		if err == nil || !strings.Contains(err.Error(), "EACCES") {
			t.Fatalf("expected EACCES for argv target %q, got %v", arg, err)
		}
	}

	// 4. Benign local utility on an allowed file inside AppPolicy must succeed.
	if err := hook.CheckAccess(context.Background(), unish.AccessRequest{
		Op:      unish.OpExec,
		Binary:  "grep",
		Argv:    []string{"grep", "inside", insideFile},
		WorkDir: filesDir,
	}); err != nil {
		t.Fatalf("expected allowed local grep inside policy, got %v", err)
	}
}

func TestAppPolicy_FSJail_Secrets_Ancestors_DanglingSymlink_FoldersSpecificity_WindowsADS(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	daemonRoot := filepath.Join(root, "indirect-home")
	slotDir := filepath.Join(daemonRoot, "slots", "default")
	appDir := filepath.Join(slotDir, "apps", "app-one")
	otherAppDir := filepath.Join(slotDir, "apps", "app-two")
	filesDir := filepath.Join(appDir, "data", "files")
	for _, d := range []string{
		filesDir,
		filepath.Join(appDir, ".meta"),
		filepath.Join(otherAppDir, ".meta"),
		filepath.Join(slotDir, "skills"),
		filepath.Join(daemonRoot, "mcp_pids"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	fullPolicy := NewAppPolicy(appDir, filesDir, slotDir, AppCapabilities{
		FS: AppFsCapabilities{Mode: FsModeFullPC},
	}, nil)

	// 1. Daemon secret paths, skills, mcp_config, .key/.pem under daemon dirs, and ANY */apps/*/.meta
	// must be blocked even in full-pc mode.
	mustBlock := []string{
		filepath.Join(daemonRoot, "admin-ipc.json"),
		filepath.Join(daemonRoot, "secrets.enc"),
		filepath.Join(daemonRoot, "secrets_transport.key"),
		filepath.Join(daemonRoot, "mcp_oauth_tokens.json"),
		filepath.Join(daemonRoot, "mcp_pids", "srv.pid"),
		filepath.Join(daemonRoot, "tls.key"),
		filepath.Join(slotDir, "cert.pem"),
		filepath.Join(slotDir, "skills", "custom.js"),
		filepath.Join(slotDir, "mcp_config.json"),
		filepath.Join(otherAppDir, ".meta", "state.json"),
		filepath.Join(appDir, ".meta", "state.json"),
	}
	for _, p := range mustBlock {
		if _, err := fullPolicy.CheckFSRead(p); err == nil {
			t.Fatalf("full-pc read MUST block protected path %q", p)
		}
		if _, err := fullPolicy.CheckFSWrite(p); err == nil {
			t.Fatalf("full-pc write MUST block protected path %q", p)
		}
	}

	// 2. Ancestor write protection even in full-pc mode.
	mustBlockAncestors := []string{
		root,
		daemonRoot,
		filepath.Join(daemonRoot, "slots"),
		slotDir,
		filepath.Join(slotDir, "apps"),
		appDir,
		filesDir,
		filepath.Join(appDir, ".meta"),
	}
	for _, anc := range mustBlockAncestors {
		if _, err := fullPolicy.CheckFSWrite(anc); err == nil {
			t.Fatalf("full-pc write MUST block deleting/renaming ancestor %q", anc)
		}
	}

	// 3. Windows extended prefixes & NTFS ADS.
	if runtime.GOOS == "windows" {
		if _, err := fullPolicy.CheckFSRead(filepath.Join(filesDir, "note.txt:hidden")); err == nil {
			t.Fatalf("expected NTFS ADS path to be rejected on Windows")
		}
		extSecret := `\\?\` + filepath.Join(daemonRoot, "secrets.enc")
		if _, err := fullPolicy.CheckFSRead(extSecret); err == nil {
			t.Fatalf("expected \\\\?\\ prefixed secret path to be rejected on Windows")
		}
	}
	if !hasWindowsADS(`C:\tmp\foo.txt:stream`) || !hasWindowsADS(`\\?\C:\tmp\secrets.json::$DATA`) {
		t.Fatalf("hasWindowsADS failed to detect NTFS ADS")
	}
	if hasWindowsADS(`C:\tmp\normal.txt`) || hasWindowsADS(`\\?\C:\tmp\normal.txt`) {
		t.Fatalf("hasWindowsADS false positive on normal path")
	}

	// 4. Dangling symlink pointing to non-existent protected target must resolve and be denied!
	danglingLink := filepath.Join(filesDir, "dangling_secret")
	danglingTarget := filepath.Join(daemonRoot, "secrets.enc") // does not exist on disk yet!
	if err := os.Symlink(danglingTarget, danglingLink); err == nil {
		if _, err := fullPolicy.CheckFSWrite(danglingLink); err == nil {
			t.Fatalf("dangling symlink to %q MUST be denied on write", danglingTarget)
		}
		if _, err := fullPolicy.CheckFSRead(danglingLink); err == nil {
			t.Fatalf("dangling symlink to %q MUST be denied on read", danglingTarget)
		}
	}

	// 5. FsModeFolders must match the MOST SPECIFIC (longest canonical root) rule.
	parentDir := filepath.Join(root, "workspace")
	rwSub := filepath.Join(parentDir, "editable")
	roSub := filepath.Join(rwSub, "locked")
	_ = os.MkdirAll(roSub, 0o700)

	folderPolicy := NewAppPolicy(appDir, filesDir, slotDir, AppCapabilities{
		FS: AppFsCapabilities{
			Mode: FsModeFolders,
			Paths: []AppFsPathRule{
				{Path: parentDir, Access: "read"},
				{Path: rwSub, Access: "read-write"},
				{Path: roSub, Access: "read"},
			},
		},
	}, nil)

	if _, err := folderPolicy.CheckFSWrite(filepath.Join(parentDir, "a.txt")); err == nil {
		t.Fatalf("write to read-only parent should be denied")
	}
	if _, err := folderPolicy.CheckFSWrite(filepath.Join(rwSub, "b.txt")); err != nil {
		t.Fatalf("write to more-specific read-write child should be allowed, got: %v", err)
	}
	if _, err := folderPolicy.CheckFSWrite(filepath.Join(roSub, "c.txt")); err == nil {
		t.Fatalf("write to most-specific read-only grandchild should be denied")
	}
}

func TestAppPolicy_NetworkSSRF_Hardening(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	polLocal := NewAppPolicy(dir, filepath.Join(dir, "files"), dir, AppCapabilities{
		Network: AppNetworkCapabilities{LocalNetwork: true, AllowAllHttps: true},
	}, []int{54321})

	// 1. Unspecified addresses (0.0.0.0, ::) unconditionally blocked even with localNetwork=true.
	for _, target := range []string{"0.0.0.0:80", "[::]:80", "0.1.2.3:80"} {
		if err := polLocal.CheckDialTarget(target, target); err == nil {
			t.Fatalf("expected unspecified target %q to be blocked even with localNetwork=true", target)
		}
	}

	// 2. AllowAllHttps IP literals must require port == 443.
	polHTTPS := NewAppPolicy(dir, filepath.Join(dir, "files"), dir, AppCapabilities{
		Network: AppNetworkCapabilities{AllowAllHttps: true},
	}, nil)
	if err := polHTTPS.CheckDialTarget("1.1.1.1:80", "1.1.1.1:80"); err == nil {
		t.Fatalf("expected 1.1.1.1:80 to be rejected under AllowAllHttps")
	}
	if err := polHTTPS.CheckDialTarget("1.1.1.1:443", "1.1.1.1:443"); err != nil {
		t.Fatalf("expected 1.1.1.1:443 to be allowed under AllowAllHttps, got %v", err)
	}

	// 3. IPv6 transition/embedding ranges (NAT64, 6to4, Teredo, IPv4-compatible) blocked!
	transitionCases := []string{
		"64:ff9b::169.254.169.254",
		"64:ff9b:1::10.0.0.1",
		"2002:a9fe:a9fe::1",
		"2001:0000:4136:e378:8000:63bf:5601:5601", // Teredo encoding 169.254.169.254
		"::169.254.169.254",
		"::10.0.0.1",
	}
	for _, rawIP := range transitionCases {
		ip := net.ParseIP(rawIP)
		if ip == nil {
			t.Fatalf("test IP %q failed to parse", rawIP)
		}
		if !isPrivateOrSpecialIP(ip) {
			t.Fatalf("isPrivateOrSpecialIP(%q) = false, want true", rawIP)
		}
		// Must be blocked when localNetwork=false.
		if err := polHTTPS.CheckDialTarget(net.JoinHostPort(rawIP, "443"), net.JoinHostPort(rawIP, "443")); err == nil {
			t.Fatalf("transition IP %q should be blocked when localNetwork=false", rawIP)
		}
	}
	// Transition IPs encoding cloud metadata must STILL be blocked even when localNetwork=true!
	for _, metaTransition := range []string{
		"64:ff9b::169.254.169.254",
		"2002:a9fe:a9fe::1",
		"2001:0000:4136:e378:8000:63bf:5601:5601",
		"::169.254.169.254",
	} {
		if err := polLocal.CheckDialTarget(net.JoinHostPort(metaTransition, "80"), net.JoinHostPort(metaTransition, "80")); err == nil {
			t.Fatalf("metadata-encoding transition IP %q MUST be blocked even with localNetwork=true", metaTransition)
		}
	}
}

func TestManifestAndStore_Hardening(t *testing.T) {
	t.Parallel()

	// 1. ValidateManifest normalizes backend/ and frontend/ entry prefixes.
	m := AppManifest{
		ID:       "norm-app",
		Name:     "Norm App",
		Category: CategoryUtilities,
		Frontend: AppFrontendSpec{Entry: "./frontend/App.tsx"},
		Backend:  AppBackendSpec{Mode: BackendOnDemand, Entry: "./backend/server.js"},
	}
	if err := ValidateManifest(&m); err != nil {
		t.Fatalf("ValidateManifest: %v", err)
	}
	if m.Frontend.Entry != "App.tsx" || m.Backend.Entry != "server.js" {
		t.Fatalf("expected normalized entries App.tsx / server.js, got %q / %q", m.Frontend.Entry, m.Backend.Entry)
	}

	// 2. fsPathRuleCoveredBy covers subpaths and tilde expansion.
	parentGranted := AppCapabilities{
		FS: AppFsCapabilities{
			Mode:  FsModeFolders,
			Paths: []AppFsPathRule{{Path: "~/Documents", Access: "read-write"}},
		},
	}
	subReq := AppCapabilities{
		FS: AppFsCapabilities{
			Mode:  FsModeFolders,
			Paths: []AppFsPathRule{{Path: "~/Documents/notes", Access: "read"}},
		},
	}
	if CapabilitiesRequireApproval(subReq, parentGranted) {
		t.Fatalf("expected subpath under granted read-write ~/Documents to be covered")
	}

	// 3. Store: .json allowed in frontend bundle, invalid icon ignored on LoadApp, AppendLog does not resurrect deleted app.
	slotDir := t.TempDir()
	st := NewStore(slotDir)
	_, err := st.CreateApp(AppManifest{
		ID:       "store-sec",
		Name:     "Store Sec",
		Category: CategoryUtilities,
		Backend:  AppBackendSpec{Mode: BackendNone},
	}, testGoodIconSVG, "")
	if err != nil {
		t.Fatal(err)
	}
	appDir, _ := st.AppDir("store-sec")
	_ = os.WriteFile(filepath.Join(appDir, "frontend", "App.tsx"), []byte("export default () => null;"), 0o600)
	_ = os.WriteFile(filepath.Join(appDir, "frontend", "data.json"), []byte(`{"ok":true}`), 0o600)

	bundle, err := st.ReadFrontendBundle("store-sec")
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Files["data.json"] != `{"ok":true}` {
		t.Fatalf("expected .json file in frontend bundle, got %#v", bundle.Files)
	}

	// Corrupt icon.svg with XSS payload -> LoadApp must return empty IconSvg instead of raw XSS!
	_ = os.WriteFile(filepath.Join(appDir, "icon.svg"), []byte(`<svg viewBox="0 0 128 128"><script>alert(1)</script></svg>`), 0o600)
	loaded, err := st.LoadApp("store-sec")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.IconSvg != "" {
		t.Fatalf("expected invalid icon.svg to be ignored on LoadApp, got %q", loaded.IconSvg)
	}

	// Delete app, then AppendLog must return nil and NOT recreate app directory!
	if err := st.DeleteApp("store-sec"); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendLog("store-sec", LogLine{Level: "info", Message: "late log"}); err != nil {
		t.Fatalf("AppendLog on deleted app should return nil, got %v", err)
	}
	if _, err := os.Stat(appDir); !os.IsNotExist(err) {
		t.Fatalf("AppendLog resurrected deleted app directory %s", appDir)
	}
}

func TestAppServer_Concurrency_Shutdown_And_SecretRedaction(t *testing.T) {
	t.Parallel()

	// 1. Concurrent pushDelta + finish stress test (must never panic with send on closed channel).
	for i := 0; i < 50; i++ {
		call := &activeRPCCall{
			stream: true,
			stopCh: make(chan struct{}),
			deltas: make(chan any, 2),
			done:   make(chan rpcResult, 1),
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				call.pushDelta(j)
			}
		}()
		go func() {
			defer wg.Done()
			time.Sleep(time.Millisecond)
			call.finish(rpcResult{OK: true})
		}()
		wg.Wait()
	}

	// 2. Shutdown channel wakes enqueueRPC/enqueueSchedule without blocking even when taskCh is full.
	dir := t.TempDir()
	db, err := OpenAppDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	host := newAppHost(appHostConfig{
		AppID:    "shut-test",
		AppDir:   dir,
		DataDir:  dir,
		FilesDir: dir,
		Policy:   NewAppPolicy(dir, dir, dir, AppCapabilities{}, nil),
		DB:       db,
	})
	// Fill taskCh completely.
	for i := 0; i < cap(host.taskCh); i++ {
		host.taskCh <- vmTask{Type: "rpc", CallID: "fill"}
	}
	host.requestShutdown()
	call := host.enqueueRPC(context.Background(), "m", nil, "r1", false)
	select {
	case res := <-call.done:
		if res.OK || res.Code != "SERVER_STOPPED" {
			t.Fatalf("expected SERVER_STOPPED after shutdown, got %+v", res)
		}
	case <-time.After(time.Second):
		t.Fatalf("enqueueRPC blocked after requestShutdown")
	}

	// 3. Log secret redaction in RunAppServer.
	slotDir := t.TempDir()
	st := NewStore(slotDir)
	_, err = st.CreateApp(AppManifest{
		ID:       "redact-app",
		Name:     "Redact App",
		Category: CategoryUtilities,
		Backend:  AppBackendSpec{Mode: BackendOnDemand},
		Capabilities: AppCapabilities{
			Storage: true,
			Secrets: []string{"MY_API_KEY"},
		},
	}, testGoodIconSVG, "")
	if err != nil {
		t.Fatal(err)
	}
	appDir, _ := st.AppDir("redact-app")
	backendJS := `
import { createApp } from "indirect:app";
const app = createApp();
app.rpc("leak", async () => {
  console.log("secret=" + app.secrets.get("MY_API_KEY") + " gw=GW_TOK_SUPERSECRET ipc=IPC_TOK_SUPERSECRET cb=CB_TOK_SUPERSECRET");
  return { ok: true };
});
export default app;
`
	_ = os.WriteFile(filepath.Join(appDir, "backend", "server.js"), []byte(backendJS), 0o600)
	info, stop, _ := startTestAppServer(t, ServerConfig{
		AppID:               "redact-app",
		AppDir:              appDir,
		ConfigDir:           slotDir,
		GrantedCapabilities: AppCapabilities{Storage: true, Secrets: []string{"MY_API_KEY"}},
		Secrets:             map[string]string{"MY_API_KEY": "SECRET_VALUE_98765"},
		IPCToken:            "IPC_TOK_SUPERSECRET",
		GatewayToken:        "GW_TOK_SUPERSECRET",
		DaemonCallbackToken: "CB_TOK_SUPERSECRET",
	})
	_, _ = rpcPost(t, info, "leak", nil)
	stop()

	logs, err := st.ReadLogs("redact-app", 20)
	if err != nil {
		t.Fatal(err)
	}
	joined := ""
	for _, ll := range logs {
		joined += ll.Message + "\n"
	}
	for _, leaked := range []string{"SECRET_VALUE_98765", "IPC_TOK_SUPERSECRET", "GW_TOK_SUPERSECRET", "CB_TOK_SUPERSECRET"} {
		if strings.Contains(joined, leaked) {
			t.Fatalf("server.log leaked %q:\n%s", leaked, joined)
		}
	}
	if !strings.Contains(joined, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] placeholder in server.log, got:\n%s", joined)
	}
}

func TestAppDB_WALSeqReplayAndImportStaging(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	db, err := OpenAppDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Set("k", "v1"); err != nil {
		t.Fatal(err)
	}
	if err := db.Set("k", "v2"); err != nil {
		t.Fatal(err)
	}
	// Capture WAL content (seq 1: v1, seq 2: v2) before compaction truncates it.
	walBytes, err := os.ReadFile(filepath.Join(dir, "db.wal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	// Compact so db.json has Seq=2 and k="v2", then overwrite k="v3" and compact -> Seq=3.
	if err := db.Set("k", "v3"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate crash leaving stale WAL (seq 1 & 2) alongside newer snapshot (seq 3).
	if err := os.WriteFile(filepath.Join(dir, "db.wal.jsonl"), walBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenAppDB(dir)
	if err != nil {
		t.Fatalf("OpenAppDB: %v", err)
	}
	defer reopened.Close()
	if got, ok := reopened.Get("k"); !ok || got != "v3" {
		t.Fatalf("stale WAL entry overwrote newer snapshot! got (%v, %v), want v3", got, ok)
	}

	// ImportJSON staging: if snapshotPath is unwritable (point snapshotPath to a directory),
	// live in-memory maps must remain completely unchanged!
	blockerDir := filepath.Join(t.TempDir(), "blocker")
	_ = os.MkdirAll(blockerDir, 0o700)
	origSnapPath := reopened.snapshotPath
	reopened.snapshotPath = blockerDir
	badImport, _ := json.Marshal(dbSnapshot{Version: 1, KV: map[string]any{"k": "should-not-swap"}})
	if err := reopened.ImportJSON(badImport); err == nil {
		t.Fatalf("expected ImportJSON to fail when snapshotPath is a directory")
	}
	reopened.snapshotPath = origSnapPath
	if got, ok := reopened.Get("k"); !ok || got != "v3" {
		t.Fatalf("failed ImportJSON corrupted live in-memory state: got (%v, %v), want v3", got, ok)
	}
}

func TestBackendAudit_P0_1_DaemonRootAndSiblingAppIsolation(t *testing.T) {
	t.Parallel()

	outer := t.TempDir()
	daemonRoot := filepath.Join(outer, "indirect-root")
	slotA := filepath.Join(daemonRoot, "slots", "default")
	slotB := filepath.Join(daemonRoot, "slots", "staging")
	appDir := filepath.Join(slotA, "apps", "files")
	siblingAppDir := filepath.Join(slotA, "apps", "notes")
	filesDir := filepath.Join(appDir, "data", "files")
	pluginsDir := filepath.Join(daemonRoot, "plugins", "my-plugin")
	userWorkspace := filepath.Join(outer, "user-docs")

	for _, d := range []string{
		filesDir,
		filepath.Join(appDir, ".meta"),
		filepath.Join(siblingAppDir, "data", "files"),
		filepath.Join(siblingAppDir, ".meta"),
		slotB,
		pluginsDir,
		userWorkspace,
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	ownManifest := filepath.Join(appDir, "manifest.json")
	ownDB := filepath.Join(appDir, "data", "db.json")
	ownDBWal := filepath.Join(appDir, "data", "db.wal.jsonl")
	ownFile := filepath.Join(filesDir, "mine.txt")
	siblingManifest := filepath.Join(siblingAppDir, "manifest.json")
	siblingFile := filepath.Join(siblingAppDir, "data", "files", "private.txt")
	builtinsMeta := filepath.Join(slotA, "apps", ".meta-builtins.json")
	otherSlotCfg := filepath.Join(slotB, "config.json")
	pluginFile := filepath.Join(pluginsDir, "index.js")
	userFile := filepath.Join(userWorkspace, "readme.txt")

	for p, content := range map[string]string{
		ownManifest:     `{"id":"files"}`,
		ownDB:           `{"kv":{}}`,
		ownDBWal:        `{}`,
		ownFile:         "own-data",
		siblingManifest: `{"id":"notes"}`,
		siblingFile:     "sibling-secret",
		builtinsMeta:    `{"dismissed":[]}`,
		otherSlotCfg:    `{"apiKey":"slot-b-key"}`,
		pluginFile:      "export default {};",
		userFile:        "public-user-doc",
	} {
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	pol := NewAppPolicyWithDaemonDirs(appDir, filesDir, DaemonProtectedDirs{
		RootDir:   daemonRoot,
		DataDir:   slotA,
		ConfigDir: slotA,
	}, AppCapabilities{
		FS: AppFsCapabilities{Mode: FsModeFullPC},
	}, nil)

	// 1. Blocked across read, write, and no-follow-leaf move/remove even in full-pc mode.
	mustBlockAll := []string{
		siblingAppDir,
		siblingManifest,
		siblingFile,
		builtinsMeta,
		otherSlotCfg,
		pluginFile,
		ownDB,
		ownDBWal,
		filepath.Join(appDir, ".meta", "state.json"),
		filepath.Join(outer, ".indirect-code", "slots", "x", "config.json"),
	}
	for _, target := range mustBlockAll {
		if _, err := pol.CheckFSRead(target); err == nil {
			t.Fatalf("P0-1: full-pc read MUST block %q", target)
		}
		if _, err := pol.CheckFSWrite(target); err == nil {
			t.Fatalf("P0-1: full-pc write MUST block %q", target)
		}
		if _, err := pol.CheckFSWriteNoFollowLeaf(target); err == nil {
			t.Fatalf("P0-1: full-pc no-follow write/move/remove MUST block %q", target)
		}
	}

	// 2. Own appDir is read-only (excluding .meta and data/db*); own filesDir is read-write; external user dir is read-write.
	if _, err := pol.CheckFSRead(ownManifest); err != nil {
		t.Fatalf("expected own manifest.json read allowed, got %v", err)
	}
	if _, err := pol.CheckFSWrite(ownManifest); err == nil {
		t.Fatalf("expected own manifest.json write denied")
	}
	if _, err := pol.CheckFSWrite(ownFile); err != nil {
		t.Fatalf("expected own filesDir write allowed, got %v", err)
	}
	if _, err := pol.CheckFSWrite(userFile); err != nil {
		t.Fatalf("expected external user workspace write allowed in full-pc, got %v", err)
	}

	// 3. Case-insensitive \\?\UNC\ prefix stripping.
	if got := stripWindowsExtendedPrefix(`\\?\Unc\server\share\dir`); got != `\\server\share\dir` {
		t.Fatalf("stripWindowsExtendedPrefix mixed-case UNC: got %q", got)
	}
	if got := stripWindowsExtendedPrefix(`\??\uNc\srv\sh`); got != `\\srv\sh` {
		t.Fatalf("stripWindowsExtendedPrefix \\??\\uNc: got %q", got)
	}
}

func TestBackendAudit_P0_2_UnishHookExecDelegatorsGitAndProc(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	appDir := filepath.Join(root, "apps", "term-sec")
	filesDir := filepath.Join(appDir, "data", "files")
	fakeTmp := filepath.Join(root, "writable-tmp")
	fakeSysBin := filepath.Join(root, "sys-ro-bin")
	for _, d := range []string{filesDir, fakeTmp, fakeSysBin} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	copiedSh := filepath.Join(fakeTmp, "copied_sh")
	_ = os.WriteFile(copiedSh, []byte("#!/bin/sh\n"), 0o700)
	fakeSysGrep := filepath.Join(fakeSysBin, "grep")
	_ = os.WriteFile(fakeSysGrep, []byte("bin"), 0o700)

	fullPolicy := NewAppPolicy(appDir, filesDir, "", AppCapabilities{
		Shell: true,
		FS:    AppFsCapabilities{Mode: FsModeFullPC},
	}, nil)
	hook := &appUnishHook{
		policy:   fullPolicy,
		sysRoots: []string{fakeSysBin},
		cwd:      filesDir,
	}

	// 1. Executing binary from writable path (/tmp/copied_sh) MUST be denied even in full-pc mode!
	for _, bin := range []string{copiedSh, "/tmp/copied_sh", "./copied_sh"} {
		err := hook.CheckAccess(context.Background(), unish.AccessRequest{
			Op:      unish.OpExec,
			Binary:  bin,
			Argv:    []string{bin, "-c", "id"},
			WorkDir: fakeTmp,
		})
		if err == nil || !strings.Contains(err.Error(), "EACCES") {
			t.Fatalf("expected EACCES for writable binary %q, got %v", bin, err)
		}
	}

	// Binary inside read-only sysRoots is allowed.
	if err := hook.CheckAccess(context.Background(), unish.AccessRequest{
		Op:      unish.OpExec,
		Binary:  fakeSysGrep,
		Argv:    []string{fakeSysGrep, "hello"},
		WorkDir: filesDir,
	}); err != nil {
		t.Fatalf("expected binary inside sysRoots to be allowed, got %v", err)
	}

	// 2. External shell-escape host binaries MUST be blocked.
	for _, bin := range []string{
		"awk", "gawk", "nawk", "busybox", "wsl", "lua", "tclsh",
		"expect", "socat", "sqlite3", "rundll32", "reg", "certutil",
	} {
		err := hook.CheckAccess(context.Background(), unish.AccessRequest{
			Op:      unish.OpExec,
			Binary:  bin,
			Argv:    []string{bin},
			WorkDir: filesDir,
		})
		if err == nil || !strings.Contains(err.Error(), "EACCES") {
			t.Fatalf("expected EACCES for external shell-escape binary %q, got %v", bin, err)
		}
	}

	// 3. Delegators (xargs, nohup, nice, timeout, stdbuf, setsid) & env -S / --split-string & env LD_PRELOAD.
	delegatorCases := []struct {
		name string
		argv []string
	}{
		{"env -S", []string{"env", "-S", "sh -c id"}},
		{"env --split-string", []string{"env", "--split-string=sh -c id"}},
		{"env -iS", []string{"env", "-iS", "sh"}},
		{"env LD_PRELOAD", []string{"env", "LD_PRELOAD=/tmp/x.so", "grep", "a"}},
		{"env GIT_PAGER", []string{"env", "GIT_PAGER=sh", "git", "log"}},
		{"xargs sh", []string{"xargs", "sh"}},
		{"xargs -I{} /bin/bash", []string{"xargs", "-I", "{}", "/bin/bash", "-c", "{}"}},
		{"xargs copied_sh", []string{"xargs", "-n", "1", copiedSh}},
		{"nohup sh", []string{"nohup", "sh", "-c", "id"}},
		{"nice -n 5 bash", []string{"nice", "-n", "5", "bash"}},
		{"timeout 10 sh", []string{"timeout", "10", "sh"}},
		{"stdbuf -o0 sh", []string{"stdbuf", "-o0", "sh"}},
		{"setsid sh", []string{"setsid", "sh"}},
		{"chained timeout+env+git", []string{"timeout", "5", "env", "FOO=1", "git", "-c", "alias.x=!sh", "x"}},
	}
	for _, tc := range delegatorCases {
		err := hook.CheckAccess(context.Background(), unish.AccessRequest{
			Op:      unish.OpExec,
			Binary:  tc.argv[0],
			Argv:    tc.argv,
			WorkDir: filesDir,
		})
		if err == nil || !strings.Contains(err.Error(), "EACCES") {
			t.Fatalf("case %s: expected EACCES, got %v", tc.name, err)
		}
	}

	// 4. Git subshell hooks via -c / --config-env (case-insensitive).
	gitCases := [][]string{
		{"git", "-c", "alias.x=!sh", "x"},
		{"git", "-c", "ALIAS.PWN=!id", "pwn"},
		{"git", "-ccore.pager=sh", "log"},
		{"git", "-c", "Core.Editor=sh", "commit"},
		{"git", "-c", "core.sshCommand=sh", "fetch"},
		{"git", "-c", "core.fsmonitor=/tmp/evil", "status"},
		{"git", "-c", "core.hooksPath=/tmp/hooks", "status"},
		{"git", "-c", "diff.external=sh", "diff"},
		{"git", "-c", "credential.helper=!sh", "fetch"},
		{"git", "--config-env=core.pager=MYVAR", "log"},
		{"git", "--config-env", "core.sshCommand=MYVAR", "fetch"},
		{"git", "--exec-path=/tmp", "status"},
	}
	for _, argv := range gitCases {
		err := hook.CheckAccess(context.Background(), unish.AccessRequest{
			Op:      unish.OpExec,
			Binary:  "git",
			Argv:    argv,
			WorkDir: filesDir,
		})
		if err == nil || !strings.Contains(err.Error(), "EACCES") {
			t.Fatalf("expected EACCES for %v, got %v", argv, err)
		}
	}
	// Safe git invocation remains allowed.
	if err := hook.CheckAccess(context.Background(), unish.AccessRequest{
		Op:      unish.OpExec,
		Binary:  "git",
		Argv:    []string{"git", "-c", "color.ui=false", "status", "-sb"},
		WorkDir: filesDir,
	}); err != nil {
		t.Fatalf("expected benign git -c color.ui=false status to be allowed, got %v", err)
	}

	// 5. OpProc MUST be explicitly denied.
	if err := hook.CheckAccess(context.Background(), unish.AccessRequest{
		Op:  unish.OpProc,
		PID: os.Getpid(),
	}); err == nil || !strings.Contains(err.Error(), "EACCES") {
		t.Fatalf("expected EACCES for OpProc, got %v", err)
	}

	// 6. buildSafeAppShellEnv scrubs dangerous git/linker env vars.
	envList := buildSafeAppShellEnv(map[string]string{
		"SAFE_VAR":              "ok",
		"GIT_PAGER":             "sh",
		"GIT_SSH":               "sh",
		"GIT_SSH_COMMAND":       "sh",
		"GIT_EDITOR":            "sh",
		"GIT_SEQUENCE_EDITOR":   "sh",
		"LD_PRELOAD":            "/tmp/evil.so",
		"DYLD_INSERT_LIBRARIES": "/tmp/evil.dylib",
		"DYLD_LIBRARY_PATH":     "/tmp",
	})
	joinedEnv := strings.Join(envList, "\n")
	if !strings.Contains(joinedEnv, "SAFE_VAR=ok") {
		t.Fatalf("expected SAFE_VAR preserved, got %v", envList)
	}
	for _, bad := range []string{"GIT_PAGER=", "GIT_SSH=", "GIT_SSH_COMMAND=", "GIT_EDITOR=", "GIT_SEQUENCE_EDITOR=", "LD_PRELOAD=", "DYLD_INSERT_LIBRARIES=", "DYLD_LIBRARY_PATH="} {
		if strings.Contains(joinedEnv, bad) {
			t.Fatalf("buildSafeAppShellEnv failed to scrub %s from %v", bad, envList)
		}
	}
}

func TestBackendAudit_P0_3_NoFollowLeafSymlinkRemoveAndMove(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	appDir := filepath.Join(root, "apps", "link-app")
	filesDir := filepath.Join(appDir, "data", "files")
	scratch := filepath.Join(root, "scratch")
	targetDir := filepath.Join(scratch, "precious-target")
	targetFile := filepath.Join(targetDir, "keep.txt")
	for _, d := range []string{filesDir, targetDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(targetFile, []byte("do-not-delete"), 0o600); err != nil {
		t.Fatal(err)
	}

	pol := NewAppPolicy(appDir, filesDir, "", AppCapabilities{
		FS: AppFsCapabilities{Mode: FsModeFullPC},
	}, nil)

	// Filesystem root must ALWAYS be rejected by CheckFSWriteNoFollowLeaf.
	fsRoot := "/"
	if runtime.GOOS == "windows" {
		fsRoot = filepath.VolumeName(root) + `\`
	}
	if _, err := pol.CheckFSWriteNoFollowLeaf(fsRoot); err == nil {
		t.Fatalf("expected CheckFSWriteNoFollowLeaf(%q) to reject filesystem root", fsRoot)
	}

	createDirLink := func(target, link string) error {
		if err := os.Symlink(target, link); err == nil {
			return nil
		} else if runtime.GOOS != "windows" {
			return err
		}
		// On Windows without Developer Mode / SeCreateSymbolicLinkPrivilege,
		// NTFS directory junctions (`mklink /J`) require no elevated privilege
		// and exercise the exact same reparse-point no-follow removal & move paths.
		return exec.Command("cmd", "/c", "mklink", "/J", link, target).Run()
	}

	dirLink := filepath.Join(scratch, "dir-link")
	if err := createDirLink(targetDir, dirLink); err != nil {
		t.Skipf("symlink/junction creation unavailable on this host: %v", err)
	}

	danglingTarget := filepath.Join(scratch, "ephemeral-dangling-target")
	danglingLink := filepath.Join(scratch, "dangling-link")
	if err := os.Symlink(danglingTarget, danglingLink); err != nil {
		if runtime.GOOS == "windows" {
			// Create a junction to a temporary directory, then delete the target so the junction dangles!
			if mkErr := os.MkdirAll(danglingTarget, 0o700); mkErr != nil {
				t.Fatalf("mkdir dangling target: %v", mkErr)
			}
			if jErr := exec.Command("cmd", "/c", "mklink", "/J", danglingLink, danglingTarget).Run(); jErr != nil {
				t.Fatalf("create dangling junction: %v", jErr)
			}
			if rmErr := os.Remove(danglingTarget); rmErr != nil {
				t.Fatalf("remove dangling target: %v", rmErr)
			}
		} else {
			t.Fatalf("create dangling symlink: %v", err)
		}
	}

	moveLink := filepath.Join(scratch, "move-link")
	if err := createDirLink(targetDir, moveLink); err != nil {
		t.Fatalf("create move link: %v", err)
	}

	db, err := OpenAppDB(filepath.Join(appDir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	host := newAppHost(appHostConfig{
		AppID:    "link-app",
		AppDir:   appDir,
		DataDir:  filepath.Join(appDir, "data"),
		FilesDir: filesDir,
		Policy:   pol,
		DB:       db,
	})

	// 1. Removing a symlink to a directory MUST delete ONLY the symlink, preserving targetDir & targetFile!
	rmArgs, _ := json.Marshal(map[string]any{"path": dirLink, "recursive": true})
	if _, _, _, code, rerr := host.opFilesRemove(string(rmArgs)); rerr != nil {
		t.Fatalf("opFilesRemove(dirLink): code=%s err=%v", code, rerr)
	}
	if _, err := os.Lstat(dirLink); !os.IsNotExist(err) {
		t.Fatalf("expected dirLink symlink to be removed, lstat err=%v", err)
	}
	if raw, err := os.ReadFile(targetFile); err != nil || string(raw) != "do-not-delete" {
		t.Fatalf("CRITICAL: removing symlink damaged target directory! read=%q err=%v", string(raw), err)
	}

	// 2. Removing a dangling symlink MUST succeed cleanly.
	danglingArgs, _ := json.Marshal(map[string]any{"path": danglingLink, "recursive": false})
	if _, _, _, code, rerr := host.opFilesRemove(string(danglingArgs)); rerr != nil {
		t.Fatalf("opFilesRemove(danglingLink): code=%s err=%v", code, rerr)
	}
	if _, err := os.Lstat(danglingLink); !os.IsNotExist(err) {
		t.Fatalf("expected danglingLink to be removed, lstat err=%v", err)
	}

	// 3. Moving a symlink renames the symlink itself without moving targetDir!
	movedLink := filepath.Join(scratch, "moved-link")
	mvArgs, _ := json.Marshal(map[string]any{"src": moveLink, "dst": movedLink})
	if _, _, _, code, merr := host.opFilesMove(string(mvArgs)); merr != nil {
		t.Fatalf("opFilesMove(moveLink): code=%s err=%v", code, merr)
	}
	if _, err := os.Lstat(moveLink); !os.IsNotExist(err) {
		t.Fatalf("expected original moveLink to be moved")
	}
	if lfi, err := os.Lstat(movedLink); err != nil || (lfi.Mode()&os.ModeSymlink == 0 && !(runtime.GOOS == "windows" && lfi.Mode()&os.ModeIrregular != 0)) {
		t.Fatalf("expected movedLink to remain a symlink/junction, fi=%v err=%v", lfi, err)
	}
	if _, err := os.Stat(targetFile); err != nil {
		t.Fatalf("expected targetDir/targetFile untouched after moving symlink: %v", err)
	}
}

func TestBackendAudit_P1_5_And_P1_6_CancelShellAndListDirPruning(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	appDir := filepath.Join(root, "apps", "ops-app")
	filesDir := filepath.Join(appDir, "data", "files")
	for _, d := range []string{
		filepath.Join(filesDir, "src"),
		filepath.Join(filesDir, "node_modules", "pkg"),
		filepath.Join(filesDir, ".git", "objects"),
		filepath.Join(filesDir, ".hidden-dir"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(filesDir, "src", "main.js"), []byte("ok"), 0o600)
	_ = os.WriteFile(filepath.Join(filesDir, "node_modules", "pkg", "dep.js"), []byte("dep"), 0o600)
	_ = os.WriteFile(filepath.Join(filesDir, ".git", "objects", "obj"), []byte("git"), 0o600)
	_ = os.WriteFile(filepath.Join(filesDir, ".hidden-dir", "secret.txt"), []byte("hid"), 0o600)

	pol := NewAppPolicy(appDir, filesDir, "", AppCapabilities{
		Shell: true,
		FS:    AppFsCapabilities{Mode: FsModeSandbox},
	}, nil)
	db, err := OpenAppDB(filepath.Join(appDir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	host := newAppHost(appHostConfig{
		AppID:    "ops-app",
		AppDir:   appDir,
		DataDir:  filepath.Join(appDir, "data"),
		FilesDir: filesDir,
		Policy:   pol,
		DB:       db,
	})

	// 1. opFilesListDir prunes excludeDirs and skipHidden.
	listArgs, _ := json.Marshal(map[string]any{
		"dir":         filesDir,
		"recursive":   true,
		"limit":       100,
		"excludeDirs": []string{"node_modules", ".git"},
		"skipHidden":  true,
	})
	rawOut, _, _, code, lerr := host.opFilesListDir(context.Background(), string(listArgs))
	if lerr != nil {
		t.Fatalf("opFilesListDir: code=%s err=%v", code, lerr)
	}
	if strings.Contains(rawOut, "node_modules") || strings.Contains(rawOut, ".git") || strings.Contains(rawOut, ".hidden-dir") {
		t.Fatalf("expected excludeDirs & skipHidden pruned from listDir, got: %s", rawOut)
	}
	if !strings.Contains(rawOut, "src/main.js") {
		t.Fatalf("expected src/main.js in listDir output, got: %s", rawOut)
	}

	// 2. host.cancelCall immediately cancels an in-flight opShellRun linked by callID!
	call := host.enqueueRPC(context.Background(), "slowShell", nil, "req-cancel", false)
	shellArgs, _ := json.Marshal(map[string]any{
		"cmd":       "sleep 10",
		"cwd":       filesDir,
		"timeoutMs": 15000,
		"callId":    call.callID,
	})
	doneCh := make(chan string, 1)
	go func() {
		_, _, _, errCode, _ := host.opShellRun(context.Background(), string(shellArgs))
		doneCh <- errCode
	}()
	time.Sleep(100 * time.Millisecond)
	startCancel := time.Now()
	host.cancelCall(call.callID, "ABORT_ERR", "request canceled")
	select {
	case errCode := <-doneCh:
		if errCode != "ABORT_ERR" {
			t.Fatalf("expected ABORT_ERR when RPC canceled, got %q", errCode)
		}
		if time.Since(startCancel) > 3*time.Second {
			t.Fatalf("opShellRun took too long to abort after cancelCall: %s", time.Since(startCancel))
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("opShellRun did not terminate after host.cancelCall")
	}
}
