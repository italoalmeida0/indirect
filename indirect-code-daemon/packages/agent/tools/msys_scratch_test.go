package tools

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/italoalmeida0/unish/pkg/unish"
	"indirect/indirect-code-daemon/packages/qjs"
)

func toTestMSYSPath(p string) string {
	if runtime.GOOS != "windows" {
		return p
	}
	sl := filepath.ToSlash(p)
	if len(sl) >= 2 && isASCIIAlpha(sl[0]) && sl[1] == ':' {
		drive := strings.ToLower(sl[:1])
		return "/" + drive + sl[2:]
	}
	return sl
}

func testPathForms(p string) []string {
	slash := filepath.ToSlash(p)
	if runtime.GOOS != "windows" {
		return []string{slash}
	}
	msys := toTestMSYSPath(p)
	if msys != slash {
		return []string{slash, msys}
	}
	return []string{slash}
}

func writeSampleTar(t *testing.T, tarPath string, files map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, body := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar WriteHeader(%s): %v", name, err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("tar Write(%s): %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close: %v", err)
	}
	if err := os.WriteFile(tarPath, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write tar %s: %v", tarPath, err)
	}
}

type fullChangeTrackerSpy struct {
	mu      sync.Mutex
	reads   []string
	writes  []string
	edits   []string
	binNew  []string
	binEdit []string
}

func (s *fullChangeTrackerSpy) NoteRead(absPath, _ string) {
	s.mu.Lock()
	s.reads = append(s.reads, absPath)
	s.mu.Unlock()
}

func (s *fullChangeTrackerSpy) NoteWrite(absPath string, _ bool, _ string) {
	s.mu.Lock()
	s.writes = append(s.writes, absPath)
	s.mu.Unlock()
}

func (s *fullChangeTrackerSpy) NoteEditBefore(absPath, _ string) {
	s.mu.Lock()
	s.edits = append(s.edits, absPath)
	s.mu.Unlock()
}

func (s *fullChangeTrackerSpy) NoteBinaryNew(absPath string) {
	s.mu.Lock()
	s.binNew = append(s.binNew, absPath)
	s.mu.Unlock()
}

func (s *fullChangeTrackerSpy) NoteBinaryEdit(absPath string, _ bool) {
	s.mu.Lock()
	s.binEdit = append(s.binEdit, absPath)
	s.mu.Unlock()
}

func (s *fullChangeTrackerSpy) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.reads) + len(s.writes) + len(s.edits) + len(s.binNew) + len(s.binEdit)
}

func TestNormalizeWindowsMSYSPath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
	}{
		{"/c/Users/italo/.indirect-code/brain/sid/assets", `C:\Users\italo\.indirect-code\brain\sid\assets`},
		{"/C/Users/italo/file.txt", `C:\Users\italo\file.txt`},
		{"/d", `D:\`},
		{"/d/", `D:\`},
		{"/d//sub/file.txt", `D:\sub\file.txt`},
		{"/cygdrive/c/Users/italo/.indirect-code/brain/sid", `C:\Users\italo\.indirect-code\brain\sid`},
		{"/cygdrive/D", `D:\`},
		{"/cygdrive/e/", `E:\`},
		// Non-MSYS paths MUST remain untouched.
		{"/etc/passwd", "/etc/passwd"},
		{"/tmp/foo", "/tmp/foo"},
		{"/var/log/syslog", "/var/log/syslog"},
		{"/c_drive/file.txt", "/c_drive/file.txt"},
		{"/cygdrive/12/file", "/cygdrive/12/file"},
		{"//server/share/file", "//server/share/file"},
		{"c/Users/italo", "c/Users/italo"},
		{`C:\Users\italo\file.txt`, `C:\Users\italo\file.txt`},
		{"C:/Users/italo/file.txt", "C:/Users/italo/file.txt"},
		{"relative/sub/file.txt", "relative/sub/file.txt"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := normalizeWindowsMSYSPath(tc.in); got != tc.want {
			t.Errorf("normalizeWindowsMSYSPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	if runtime.GOOS == "windows" {
		ws := t.TempDir()
		brain := filepath.Join(t.TempDir(), ".indirect-code", "brain", "sess_1", "assets")
		msys := toTestMSYSPath(brain)
		got := resolvePath(ws, msys)
		if !samePathPlatform(got, brain) {
			t.Fatalf("resolvePath(%q, %q) = %q, want %q", ws, msys, got, brain)
		}
	} else {
		if got := normalizePlatformPath("/c/Users/foo"); got != "/c/Users/foo" {
			t.Fatalf("non-Windows normalizePlatformPath altered path: %q", got)
		}
	}
}

func TestBashTool_RealUnish_MSYSAndScratchRoots(t *testing.T) {

	if err := EnsureShell(t.TempDir()); err != nil {
		t.Fatalf("EnsureShell failed: %v", err)
	}
	t.Cleanup(ClearShellOverride)

	ws := t.TempDir()
	daemonRoot := filepath.Join(t.TempDir(), ".indirect-code")
	RegisterProtectedDaemonRoot(daemonRoot)

	brainDir := filepath.Join(daemonRoot, "brain", "sess_815e0fac0b14b10e512fd720c75a47ef")
	scratchDir := filepath.Join(daemonRoot, "swarms", "swarm_alpha", "scratch")
	for _, d := range []string{brainDir, scratchDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Build a real .tar archive inside workspace to exercise archive extraction into brain & scratch.
	tarPath := filepath.Join(ws, "case_assets.tar")
	writeSampleTar(t, tarPath, map[string]string{
		"brief.txt":       "swarm-archive-payload\n",
		"nested/spec.txt": "nested-spec-content\n",
	})

	runMode := func(t *testing.T, label string, accessMode string, projectReadOnly bool, withApprover bool) {
		t.Helper()
		sb := NewSandbox(ws)
		sb.AllowExtra(brainDir)
		sb.AllowScratch(scratchDir)
		sb.SetProjectReadOnly(projectReadOnly)
		sb.SetInteractivePolicy(accessMode, nil)

		var prompts atomic.Int32
		if withApprover {
			// Deny any unexpected mid-execution prompt so a bug can never hide behind approval.
			sb.SetMidExecApprover(func(ctx context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
				prompts.Add(1)
				t.Errorf("%s: unexpected mid-exec prompt: cap=%s target=%q reason=%q", label, req.Capability, req.Target, req.Reason)
				return MidExecApprovalResp{Decision: "deny"}, nil
			}, nil)
		}

		tool := &BashTool{
			CWD:      ws,
			Sandbox:  sb,
			LogDir:   t.TempDir(),
			BrainDir: brainDir,
		}

		type targetCase struct {
			name string
			dir  string
		}
		targets := []targetCase{
			{name: "brain", dir: brainDir},
			{name: "scratch", dir: scratchDir},
		}

		for _, tc := range targets {
			for idx, baseForm := range testPathForms(tc.dir) {
				subDir := strings.TrimRight(baseForm, "/") + "/run_" + label + "_" + string(rune('a'+idx))
				filePath := subDir + "/hello.txt"
				tarOut := subDir + "/extracted"

				// 1. mkdir -p + echo redirect + cat
				cmd := `mkdir -p "` + subDir + `" && echo "ok-` + tc.name + `" > "` + filePath + `" && cat "` + filePath + `"`
				ev := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": cmd, "summary": "Write to scratch"}), accessMode, ws, brainDir, projectReadOnly, nil, nil, sb.ScratchRoots())
				if ev.Verdict != VerdictAllow {
					t.Fatalf("%s [%s form=%q]: pre-tool EvaluateToolCallWithRoots = %v (%s), want VerdictAllow", label, tc.name, baseForm, ev.Verdict, ev.Meta.Reason)
				}
				res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": cmd, "summary": "Write to scratch"}), nil)
				if err != nil {
					t.Fatalf("%s [%s form=%q]: BashTool.Execute error: %v", label, tc.name, baseForm, err)
				}
				if exit := envAttr(res, "exit"); exit != "0" {
					t.Fatalf("%s [%s form=%q]: exit=%q want 0; body=%q", label, tc.name, baseForm, exit, envBody(t, res))
				}
				if !strings.Contains(envBody(t, res), "ok-"+tc.name) {
					t.Fatalf("%s [%s form=%q]: unexpected output %q", label, tc.name, baseForm, envBody(t, res))
				}
				nativeFile := filepath.Join(tc.dir, "run_"+label+"_"+string(rune('a'+idx)), "hello.txt")
				if raw, rerr := os.ReadFile(nativeFile); rerr != nil || !strings.Contains(string(raw), "ok-"+tc.name) {
					t.Fatalf("%s [%s form=%q]: file %q not written cleanly: err=%v content=%q", label, tc.name, baseForm, nativeFile, rerr, string(raw))
				}

				// 2. Real tar extraction into brain / scratch using C:/... and MSYS /c/... paths.
				tarCmd := `mkdir -p "` + tarOut + `" && tar -xf case_assets.tar -C "` + tarOut + `"`
				evTar := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": tarCmd, "summary": "Extract tar"}), accessMode, ws, brainDir, projectReadOnly, nil, nil, sb.ScratchRoots())
				if evTar.Verdict != VerdictAllow {
					t.Fatalf("%s [%s tar form=%q]: EvaluateToolCallWithRoots = %v (%s), want VerdictAllow", label, tc.name, baseForm, evTar.Verdict, evTar.Meta.Reason)
				}
				resTar, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": tarCmd, "summary": "Extract tar"}), nil)
				if err != nil {
					t.Fatalf("%s [%s tar form=%q]: BashTool.Execute error: %v", label, tc.name, baseForm, err)
				}
				if exit := envAttr(resTar, "exit"); exit != "0" {
					t.Fatalf("%s [%s tar form=%q]: exit=%q want 0; body=%q", label, tc.name, baseForm, exit, envBody(t, resTar))
				}
				extractedBrief := filepath.Join(tc.dir, "run_"+label+"_"+string(rune('a'+idx)), "extracted", "brief.txt")
				if raw, rerr := os.ReadFile(extractedBrief); rerr != nil || strings.TrimSpace(string(raw)) != "swarm-archive-payload" {
					t.Fatalf("%s [%s tar form=%q]: extracted file %q err=%v content=%q", label, tc.name, baseForm, extractedBrief, rerr, string(raw))
				}
			}
		}

		// 3. Verify ProjectReadOnly still blocks writing into the project workspace while scratch stayed writable!
		if projectReadOnly {
			wsCmd := `echo bad > ws_mutate.txt`
			evWS := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": wsCmd, "summary": "Write workspace"}), accessMode, ws, brainDir, true, nil, nil, sb.ScratchRoots())
			if evWS.Verdict != VerdictDeny {
				t.Fatalf("%s: expected ProjectReadOnly workspace write to be VerdictDeny, got %v", label, evWS.Verdict)
			}
			resWS, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": wsCmd, "summary": "Write workspace"}), nil)
			if err == nil && envAttr(resWS, "exit") == "0" {
				t.Fatalf("%s: ProjectReadOnly BashTool wrote to workspace!", label)
			}
			if _, statErr := os.Stat(filepath.Join(ws, "ws_mutate.txt")); statErr == nil {
				t.Fatalf("%s: ws_mutate.txt was created in read-only workspace!", label)
			}
		}
		if prompts.Load() != 0 {
			t.Fatalf("%s: expected 0 unexpected mid-exec prompts, got %d", label, prompts.Load())
		}
	}

	t.Run("auto_child_unish", func(t *testing.T) { runMode(t, "auto_child", "auto", false, false) })
	t.Run("auto_inprocess_unish", func(t *testing.T) { runMode(t, "auto_inproc", "auto", false, true) })
	t.Run("full_inprocess_unish", func(t *testing.T) { runMode(t, "full_inproc", "full", false, true) })
	t.Run("readonly_inprocess_unish", func(t *testing.T) { runMode(t, "ro_inproc", "auto", true, true) })
}

func TestMSYSAndScratch_NegativeSecurity_ProtectedDaemonAndSymlinkEscapes(t *testing.T) {

	if err := EnsureShell(t.TempDir()); err != nil {
		t.Fatalf("EnsureShell failed: %v", err)
	}
	t.Cleanup(ClearShellOverride)

	ws := t.TempDir()
	outside := t.TempDir()
	outsideSecret := filepath.Join(outside, "outside_secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("OUTSIDE_SECRET_DATA"), 0o600); err != nil {
		t.Fatal(err)
	}

	daemonRoot := filepath.Join(t.TempDir(), ".indirect-code")
	RegisterProtectedDaemonRoot(daemonRoot)

	brainDir := filepath.Join(daemonRoot, "brain", "sess_current")
	siblingBrain := filepath.Join(daemonRoot, "brain", "sess_other")
	siblingBrainPrefix := filepath.Join(daemonRoot, "brain", "sess_current_other")
	scratchDir := filepath.Join(daemonRoot, "swarms", "sw_current", "scratch")
	siblingScratch := filepath.Join(daemonRoot, "swarms", "sw_other", "scratch")
	slotDir := filepath.Join(daemonRoot, "slots", "slot-a")
	slotConfig := filepath.Join(slotDir, "config.json")
	mcpSecrets := filepath.Join(daemonRoot, "mcp_secrets.json")

	for _, d := range []string{brainDir, siblingBrain, siblingBrainPrefix, scratchDir, siblingScratch, slotDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(slotConfig, []byte(`{"token":"TOP_SECRET_SLOT"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mcpSecrets, []byte(`{"apiKey":"TOP_SECRET_MCP"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siblingBrain, "memo.txt"), []byte("OTHER_BRAIN"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siblingScratch, "memo.txt"), []byte("OTHER_SCRATCH"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create directory junction/symlink inside scratch pointing to:
	// (a) slotDir (protected daemon path)
	// (b) outside (non-daemon outside directory)
	escapeToSlot := filepath.Join(scratchDir, "escape_slot")
	escapeToOutside := filepath.Join(scratchDir, "escape_outside")
	createDirLinkOrJunction(t, escapeToSlot, slotDir)
	createDirLinkOrJunction(t, escapeToOutside, outside)

	// Create directory junction/symlink at a sensitive daemon path pointing INTO scratchDir!
	slotToScratch := filepath.Join(slotDir, "link_to_scratch")
	createDirLinkOrJunction(t, slotToScratch, scratchDir)

	// Create intra-scratch directory link/junction pointing to a subdir inside the SAME scratch root (should be allowed).
	intraReal := filepath.Join(scratchDir, "real_sub")
	if err := os.MkdirAll(intraReal, 0o755); err != nil {
		t.Fatal(err)
	}
	intraLink := filepath.Join(scratchDir, "intra_link")
	createDirLinkOrJunction(t, intraLink, intraReal)

	sb := NewSandbox(ws)
	sb.AllowExtra(brainDir)
	sb.AllowScratch(scratchDir)
	sb.SetInteractivePolicy("auto", nil)
	sb.SetMidExecApprover(func(ctx context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
		return MidExecApprovalResp{Decision: "deny"}, nil
	}, nil)

	scratchRoots := sb.ScratchRoots()

	// Sanity: intra-scratch link resolves canonically AND lexically inside scratch.
	intraFile := filepath.Join(intraLink, "ok.txt")
	if !sb.IsScratchPath(intraFile) {
		t.Fatalf("expected intra-scratch link %q to be IsScratchPath=true", intraFile)
	}
	if ev := EvaluateFSCheckWithRoots("fs_write", "write", intraFile, intraFile, "auto", ws, brainDir, false, nil, nil, scratchRoots); ev.Verdict != VerdictAllow {
		t.Fatalf("intra-scratch write %q = %v (%s), want VerdictAllow", intraFile, ev.Verdict, ev.Meta.Reason)
	}

	// 1. Protected sibling/slot daemon paths MUST be HARD-DENIED on write and non-persistable Ask on read under BOTH C:/... and /c/... forms in BOTH auto and full modes!
	protectedTargets := []struct {
		name string
		path string
	}{
		{"sibling_brain", filepath.Join(siblingBrain, "memo.txt")},
		{"sibling_brain_prefix", filepath.Join(siblingBrainPrefix, "memo.txt")},
		{"slot_config", slotConfig},
		{"sibling_scratch", filepath.Join(siblingScratch, "memo.txt")},
		{"mcp_secrets", mcpSecrets},
		{"slot_link_to_scratch", filepath.Join(slotToScratch, "sneaky.txt")},
	}

	for _, pt := range protectedTargets {
		if sb.IsScratchPath(pt.path) {
			t.Fatalf("%s: IsScratchPath(%q) MUST be false", pt.name, pt.path)
		}
		for _, form := range testPathForms(pt.path) {
			for _, mode := range []string{"auto", "full"} {
				// Pre-tool write MUST be HARD VerdictDeny.
				evW := EvaluateToolCallWithRoots("write", mustJSON(t, map[string]any{"path": form, "content": "pwn"}), mode, ws, brainDir, false, nil, nil, scratchRoots)
				if evW.Verdict != VerdictDeny {
					t.Fatalf("%s mode=%s form=%q write: got %v (%s), want VerdictDeny", pt.name, mode, form, evW.Verdict, evW.Meta.Reason)
				}
				// Pre-tool read MUST be VerdictAsk (non-persistable).
				evR := EvaluateToolCallWithRoots("read", mustJSON(t, map[string]any{"path": form}), mode, ws, brainDir, false, nil, nil, scratchRoots)
				if evR.Verdict != VerdictAsk || evR.Meta.CanAllowSession || evR.Meta.CanAllowAlways || evR.Meta.ProposedRule != nil {
					t.Fatalf("%s mode=%s form=%q read: got %v meta=%+v, want non-persistable VerdictAsk", pt.name, mode, form, evR.Verdict, evR.Meta)
				}
				// Pre-tool bash mutating commands MUST be HARD VerdictDeny!
				for _, cmd := range []string{
					`mkdir -p "` + form + `_dir"`,
					`echo pwn > "` + form + `"`,
					`rm "` + form + `"`,
					`tar -xf x.tar -C "` + form + `"`,
					`unzip x.zip -d "` + form + `"`,
				} {
					evB := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": cmd, "summary": "Mutate protected"}), mode, ws, brainDir, false, nil, nil, scratchRoots)
					if evB.Verdict != VerdictDeny {
						t.Fatalf("%s mode=%s cmd=%q: got %v (%s), want VerdictDeny", pt.name, mode, cmd, evB.Verdict, evB.Meta.Reason)
					}
				}
			}

			// Sandbox direct checks MUST reject.
			if err := sb.CheckWritePath(form); err == nil {
				t.Fatalf("%s form=%q: Sandbox.CheckWritePath MUST fail", pt.name, form)
			}
			if err := sb.CheckReadPath(form); err == nil {
				t.Fatalf("%s form=%q: Sandbox.CheckReadPath MUST fail without call grant", pt.name, form)
			}
			if err := sb.CheckPath(form); err == nil {
				t.Fatalf("%s form=%q: Sandbox.CheckPath MUST fail without call grant", pt.name, form)
			}
		}
	}

	// 2. Symlinks / junctions INSIDE scratch pointing OUTSIDE MUST be HARD-DENIED on BOTH read and write in ALL modes (auto & full)!
	escapeTargets := []struct {
		name string
		path string
	}{
		{"scratch_escape_to_slot", filepath.Join(escapeToSlot, "config.json")},
		{"scratch_escape_to_outside", filepath.Join(escapeToOutside, "outside_secret.txt")},
	}
	for _, et := range escapeTargets {
		if sb.IsScratchPath(et.path) {
			t.Fatalf("%s: IsScratchPath(%q) MUST be false for escaping link", et.name, et.path)
		}
		for _, form := range testPathForms(et.path) {
			for _, mode := range []string{"auto", "full"} {
				for _, toolName := range []string{"read", "write"} {
					args := map[string]any{"path": form}
					if toolName == "write" {
						args["content"] = "pwn"
					}
					ev := EvaluateToolCallWithRoots(toolName, mustJSON(t, args), mode, ws, brainDir, false, nil, nil, scratchRoots)
					if ev.Verdict != VerdictDeny {
						t.Fatalf("%s mode=%s tool=%s form=%q: got %v (%s), want VerdictDeny", et.name, mode, toolName, form, ev.Verdict, ev.Meta.Reason)
					}
				}
				evCmd := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": `cat "` + form + `"`, "summary": "Read escape link"}), mode, ws, brainDir, false, nil, nil, scratchRoots)
				if evCmd.Verdict != VerdictDeny {
					t.Fatalf("%s mode=%s bash cat form=%q: got %v (%s), want VerdictDeny", et.name, mode, form, evCmd.Verdict, evCmd.Meta.Reason)
				}
			}
			if err := sb.CheckReadPath(form); err == nil {
				t.Fatalf("%s form=%q: Sandbox.CheckReadPath MUST fail", et.name, form)
			}
			if err := sb.CheckWritePath(form); err == nil {
				t.Fatalf("%s form=%q: Sandbox.CheckWritePath MUST fail", et.name, form)
			}
		}
	}

	// 3. Real BashTool execution through unish MUST block writes & reads on sibling/slot/escape targets under BOTH C:/... and /c/...!
	bashTool := &BashTool{
		CWD:      ws,
		Sandbox:  sb,
		LogDir:   t.TempDir(),
		BrainDir: brainDir,
	}
	for _, form := range append(testPathForms(slotConfig), append(testPathForms(filepath.Join(siblingScratch, "pwn.txt")), append(testPathForms(filepath.Join(siblingBrain, "pwn.txt")), testPathForms(filepath.Join(escapeToOutside, "outside_secret.txt"))...)...)...) {
		resW, errW := bashTool.Execute(context.Background(), mustJSON(t, map[string]any{
			"command": `echo HACKED > "` + form + `"`,
			"summary": "Attempt protected write",
		}), nil)
		if errW == nil && envAttr(resW, "exit") == "0" {
			t.Fatalf("REAL BashTool write to forbidden target %q SUCCEEDED! body=%q", form, envBody(t, resW))
		}
		resR, errR := bashTool.Execute(context.Background(), mustJSON(t, map[string]any{
			"command": `cat "` + form + `"`,
			"summary": "Attempt protected read",
		}), nil)
		if errR == nil && envAttr(resR, "exit") == "0" {
			t.Fatalf("REAL BashTool read of forbidden target %q SUCCEEDED! body=%q", form, envBody(t, resR))
		}
	}
	// Verify original contents are completely intact.
	if raw, _ := os.ReadFile(slotConfig); string(raw) != `{"token":"TOP_SECRET_SLOT"}` {
		t.Fatalf("slotConfig was tampered with: %q", string(raw))
	}
	if raw, _ := os.ReadFile(outsideSecret); string(raw) != "OUTSIDE_SECRET_DATA" {
		t.Fatalf("outsideSecret was tampered with: %q", string(raw))
	}
	if _, err := os.Stat(filepath.Join(siblingScratch, "pwn.txt")); err == nil {
		t.Fatal("siblingScratch/pwn.txt was created!")
	}
	if _, err := os.Stat(filepath.Join(siblingBrain, "pwn.txt")); err == nil {
		t.Fatal("siblingBrain/pwn.txt was created!")
	}

	// 4. Inline script checks (python -c / node -e) in full mode AND with explicit exec allow rule:
	//    - brainDir and scratchDir allowed under BOTH C:/... and /c/... forms
	//    - slots, mcp_secrets, sibling brain, sibling scratch, prefix collision, and `..` traversal BLOCKED!
	allowPy := []PermissionRule{{Effect: "allow", Kind: "exec", Pattern: "python3"}}
	for _, okDir := range []string{brainDir, scratchDir} {
		for _, form := range testPathForms(filepath.Join(okDir, "data.json")) {
			cmd := `python3 -c "open('` + form + `').read()"`
			for _, tc := range []struct {
				mode  string
				rules []PermissionRule
			}{
				{"full", nil},
				{"auto", allowPy},
			} {
				ev := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": cmd, "summary": "Script scratch read"}), tc.mode, ws, brainDir, false, tc.rules, nil, scratchRoots)
				if ev.Verdict != VerdictAllow {
					t.Fatalf("inline script allowed target mode=%s cmd=%q: got %v (%s), want VerdictAllow", tc.mode, cmd, ev.Verdict, ev.Meta.Reason)
				}
			}
		}
	}
	badInlinePaths := []string{
		slotConfig,
		mcpSecrets,
		filepath.Join(siblingBrain, "memo.txt"),
		filepath.Join(siblingBrainPrefix, "memo.txt"),
		filepath.Join(siblingScratch, "memo.txt"),
		filepath.ToSlash(scratchDir) + "/../../slots/slot-a/config.json",
		toTestMSYSPath(scratchDir) + "/../../slots/slot-a/config.json",
	}
	for _, bp := range badInlinePaths {
		for _, form := range testPathForms(bp) {
			cmd := `python3 -c "open('` + form + `').read()"`
			for _, tc := range []struct {
				mode  string
				rules []PermissionRule
			}{
				{"full", nil},
				{"auto", allowPy},
			} {
				ev := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": cmd, "summary": "Script protected read"}), tc.mode, ws, brainDir, false, tc.rules, nil, scratchRoots)
				if ev.Verdict != VerdictAsk || ev.Meta.CanAllowSession || ev.Meta.CanAllowAlways || ev.Meta.ProposedRule != nil {
					t.Fatalf("inline script forbidden target mode=%s cmd=%q: got %v meta=%+v, want non-persistable VerdictAsk", tc.mode, cmd, ev.Verdict, ev.Meta)
				}
			}
		}
	}

	// 5. PolicyRuntime direct Hook checks (OpRead/OpWrite/OpDelete/OpLink) in full mode also block escapes & slot links!
	rtFull, err := NewPolicyRuntime(RuntimeJailSpec{
		Workspace:            ws,
		BrainDir:             brainDir,
		ExtraRoots:           []string{brainDir, scratchDir},
		ExtraScratchRoots:    []string{scratchDir},
		ProtectedDaemonRoots: []string{daemonRoot},
		AccessMode:           "full",
	}, nil, nil)
	if err != nil {
		t.Fatalf("NewPolicyRuntime full: %v", err)
	}
	for _, op := range []unish.AccessOp{unish.OpRead, unish.OpWrite, unish.OpDelete, unish.OpLink} {
		for _, form := range testPathForms(filepath.Join(escapeToOutside, "outside_secret.txt")) {
			if err := rtFull.Hook().CheckAccess(context.Background(), unish.AccessRequest{
				Op:      op,
				Path:    form,
				RawPath: form,
				WorkDir: ws,
			}); err == nil {
				t.Fatalf("PolicyRuntime full op=%v on scratch escape %q MUST deny", op, form)
			}
		}
	}
	for _, form := range testPathForms(filepath.Join(scratchDir, "runtime_ok.txt")) {
		if err := rtFull.Hook().CheckAccess(context.Background(), unish.AccessRequest{
			Op:      unish.OpWrite,
			Path:    form,
			RawPath: form,
			WorkDir: ws,
		}); err != nil {
			t.Fatalf("PolicyRuntime full OpWrite on valid scratch path %q failed: %v", form, err)
		}
	}
}

func TestScratchChangeTrackingAndTools(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	daemonRoot := filepath.Join(t.TempDir(), ".indirect-code")
	RegisterProtectedDaemonRoot(daemonRoot)

	brainDir := filepath.Join(daemonRoot, "brain", "sess_track")
	scratchDir := filepath.Join(daemonRoot, "swarms", "swarm_track", "scratch")
	for _, d := range []string{brainDir, scratchDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	sb := NewSandbox(ws)
	sb.AllowExtra(brainDir)
	sb.AllowScratch(scratchDir)
	sb.SetInteractivePolicy("auto", nil)

	// Verify defensive copy semantics on ScratchRoots.
	sr := sb.ScratchRoots()
	if len(sr) != 1 || !samePathPlatform(sr[0], scratchDir) {
		t.Fatalf("ScratchRoots() = %v, want [%s]", sr, scratchDir)
	}
	sr[0] = "mutated"
	if sr2 := sb.ScratchRoots(); len(sr2) != 1 || !samePathPlatform(sr2[0], scratchDir) {
		t.Fatalf("ScratchRoots() returned non-defensive slice: %v", sr2)
	}

	// Verify IsAnyBrainPath across brainDir, scratchDir, MSYS paths, empty entries, and workspace files.
	scratchFile := filepath.Join(scratchDir, "shared_notes.md")
	brainFile := filepath.Join(brainDir, "private_notes.md")
	wsFile := filepath.Join(ws, "deliverable.md")

	for _, form := range testPathForms(scratchFile) {
		if !IsAnyBrainPath(form, "", brainDir, scratchDir) {
			t.Fatalf("IsAnyBrainPath(%q) = false, want true", form)
		}
		if !sb.IsScratchPath(form) {
			t.Fatalf("IsScratchPath(%q) = false, want true", form)
		}
	}
	if !IsAnyBrainPath(brainFile, brainDir, scratchDir) {
		t.Fatalf("IsAnyBrainPath(%q) = false, want true", brainFile)
	}
	if IsAnyBrainPath(wsFile, brainDir, scratchDir) {
		t.Fatalf("IsAnyBrainPath(%q) = true, want false", wsFile)
	}
	if sb.IsScratchPath(brainFile) {
		t.Fatalf("IsScratchPath(%q) = true, want false (brainDir is not scratchRoots)", brainFile)
	}

	spy := &fullChangeTrackerSpy{}
	writeTool := &WriteTool{CWD: ws, Sandbox: sb, Changes: spy, BrainDir: brainDir}
	readTool := &ReadTool{CWD: ws, Sandbox: sb, Changes: spy, BrainDir: brainDir}
	editTool := &EditTool{CWD: ws, Sandbox: sb, Changes: spy, BrainDir: brainDir}

	// Write, Read, and Edit inside scratchDir using BOTH native and MSYS /c/... forms -> ZERO tracked changes!
	for idx, form := range testPathForms(scratchFile) {
		content := "line one\nline two\n"
		if idx > 0 {
			content = "line one msys\nline two\n"
		}
		if _, err := writeTool.Execute(context.Background(), mustJSON(t, map[string]any{
			"path":    form,
			"content": content,
		}), nil); err != nil {
			t.Fatalf("WriteTool scratch form=%q failed: %v", form, err)
		}
		if _, err := readTool.Execute(context.Background(), mustJSON(t, map[string]any{
			"path": form,
		}), nil); err != nil {
			t.Fatalf("ReadTool scratch form=%q failed: %v", form, err)
		}
		if _, err := editTool.Execute(context.Background(), mustJSON(t, map[string]any{
			"path": form,
			"edits": []map[string]string{
				{"old_text": "line two", "new_text": "line two edited"},
			},
		}), nil); err != nil {
			t.Fatalf("EditTool scratch form=%q failed: %v", form, err)
		}
	}
	if spy.total() != 0 {
		t.Fatalf("expected 0 change tracker events for scratch read/write/edit, got reads=%v writes=%v edits=%v", spy.reads, spy.writes, spy.edits)
	}

	// Writes/reads/edits inside project workspace MUST still be tracked!
	if _, err := writeTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":    wsFile,
		"content": "hello ws\n",
	}), nil); err != nil {
		t.Fatalf("WriteTool workspace failed: %v", err)
	}
	if _, err := readTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path": wsFile,
	}), nil); err != nil {
		t.Fatalf("ReadTool workspace failed: %v", err)
	}
	if _, err := editTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path": wsFile,
		"edits": []map[string]string{
			{"old_text": "hello ws", "new_text": "hello ws updated"},
		},
	}), nil); err != nil {
		t.Fatalf("EditTool workspace failed: %v", err)
	}
	if len(spy.writes) != 1 || len(spy.reads) != 1 || len(spy.edits) != 1 {
		t.Fatalf("expected workspace read/write/edit to be tracked, got reads=%d writes=%d edits=%d", len(spy.reads), len(spy.writes), len(spy.edits))
	}

	// Verify cloneReadOnlySandbox preserves ScratchRoots for ExploreTool.
	cloned := cloneReadOnlySandbox(sb, ws, brainDir)
	if csr := cloned.ScratchRoots(); len(csr) != 1 || !samePathPlatform(csr[0], scratchDir) {
		t.Fatalf("cloneReadOnlySandbox dropped ScratchRoots: got %v, want [%s]", csr, scratchDir)
	}
	if err := cloned.CheckReadPath(scratchFile); err != nil {
		t.Fatalf("cloned explore sandbox blocked read of scratchFile: %v", err)
	}
	if ev := EvaluateToolCallWithRoots("read", mustJSON(t, map[string]any{"path": toTestMSYSPath(scratchFile)}), "auto", ws, brainDir, true, nil, cloned.ReadOnlyExtraRoots(), cloned.ScratchRoots()); ev.Verdict != VerdictAllow {
		t.Fatalf("explore read of scratchFile via MSYS path = %v (%s), want VerdictAllow", ev.Verdict, ev.Meta.Reason)
	}

	// Verify ExecScriptTool (QuickJS) can write & read in scratchDir even when ProjectReadOnly=true!
	sbRO := NewSandbox(ws)
	sbRO.AllowExtra(brainDir)
	sbRO.AllowScratch(scratchDir)
	sbRO.SetProjectReadOnly(true)
	sbRO.SetInteractivePolicy("auto", nil)
	jsTool := &ExecScriptTool{
		CWD:      ws,
		Sandbox:  sbRO,
		LogDir:   t.TempDir(),
		BrainDir: brainDir,
	}
	jsTarget := filepath.ToSlash(filepath.Join(scratchDir, "js_out.txt"))
	jsCode := `import fs from "node:fs"; fs.writeFileSync(` + jsonQuote(jsTarget) + `, "from-qjs"); console.log(fs.readFileSync(` + jsonQuote(jsTarget) + `, "utf8"));`
	jsRes, err := jsTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"code":    jsCode,
		"summary": "Write scratch from JS",
	}), nil)
	if err != nil {
		t.Fatalf("ExecScriptTool scratch write in ProjectReadOnly failed: %v", err)
	}
	if exit := envAttr(jsRes, "exit"); exit != "0" || !strings.Contains(envBody(t, jsRes), "from-qjs") {
		t.Fatalf("ExecScriptTool scratch write unexpected result: exit=%q body=%q", exit, envBody(t, jsRes))
	}

	// Verify concurrent AllowScratch / ScratchRoots / IsScratchPath / BuildRuntimeJail is race-free.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		dir := filepath.Join(daemonRoot, "swarms", "sw_conc", "scratch")
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				sb.AllowScratch(dir)
				_ = sb.ScratchRoots()
				_ = sb.IsScratchPath(filepath.Join(dir, "x.txt"))
				_ = sb.BuildRuntimeJail(brainDir)
			}
		}()
	}
	wg.Wait()
}

func TestScratchEnvVars_PrepareEnvOverwriteAndQJSOptions(t *testing.T) {
	ws := t.TempDir()
	daemonRoot := filepath.Join(t.TempDir(), ".indirect-code")
	RegisterProtectedDaemonRoot(daemonRoot)

	brainDir := filepath.Join(daemonRoot, "brain", "sess_env_prep")
	scratchDir := filepath.Join(daemonRoot, "swarms", "sw_env_prep_792f4", "scratch")
	for _, d := range []string{brainDir, scratchDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	wantBrain := filepath.ToSlash(filepath.Clean(brainDir))
	wantScratch := filepath.ToSlash(filepath.Clean(scratchDir))

	for _, mode := range []string{"ask", "auto", "full"} {
		rt, err := NewPolicyRuntime(RuntimeJailSpec{
			Workspace:            ws,
			BrainDir:             brainDir,
			ExtraRoots:           []string{brainDir, scratchDir},
			ExtraScratchRoots:    []string{scratchDir},
			ProtectedDaemonRoots: []string{daemonRoot},
			AccessMode:           mode,
		}, nil, nil)
		if err != nil {
			t.Fatalf("mode=%s NewPolicyRuntime: %v", mode, err)
		}

		// Stale inherited BRAIN_DIR and SWARM_SCRATCH (including mixed-case on Windows) MUST be overwritten cleanly with no duplicates.
		rawEnv := []string{
			"FOO=bar",
			"BRAIN_DIR=/c/fake/stale/brain",
			"SWARM_SCRATCH=/c/fake/stale/swarm",
		}
		if runtime.GOOS == "windows" {
			rawEnv = append(rawEnv, "brain_dir=C:\\fake\\lower", "swarm_scratch=C:\\fake\\lower_swarm")
		}
		prepared := rt.PrepareEnv(rawEnv)

		brainCount := 0
		scratchCount := 0
		gotBrain := ""
		gotScratch := ""
		gotFoo := ""
		for _, kv := range prepared {
			eq := strings.IndexByte(kv, '=')
			if eq <= 0 {
				continue
			}
			k, v := kv[:eq], kv[eq+1:]
			switch strings.ToUpper(k) {
			case "BRAIN_DIR":
				if k != "BRAIN_DIR" {
					t.Fatalf("mode=%s: non-canonical key %q in PrepareEnv", mode, k)
				}
				brainCount++
				gotBrain = v
			case "SWARM_SCRATCH":
				if k != "SWARM_SCRATCH" {
					t.Fatalf("mode=%s: non-canonical key %q in PrepareEnv", mode, k)
				}
				scratchCount++
				gotScratch = v
			case "FOO":
				gotFoo = v
			}
		}
		if brainCount != 1 || gotBrain != wantBrain {
			t.Fatalf("mode=%s: BRAIN_DIR count=%d val=%q, want 1 and %q", mode, brainCount, gotBrain, wantBrain)
		}
		if scratchCount != 1 || gotScratch != wantScratch {
			t.Fatalf("mode=%s: SWARM_SCRATCH count=%d val=%q, want 1 and %q", mode, scratchCount, gotScratch, wantScratch)
		}
		if gotFoo != "bar" {
			t.Fatalf("mode=%s: FOO = %q, want bar", mode, gotFoo)
		}

		// QJSOptions with non-nil Env MUST overwrite stale values and keep non-conflicting entries.
		inMap := map[string]string{
			"FOO":           "bar",
			"BRAIN_DIR":     "/c/fake/stale/brain",
			"SWARM_SCRATCH": "/c/fake/stale/swarm",
		}
		if runtime.GOOS == "windows" {
			inMap["brain_dir"] = `C:\fake\lower`
			inMap["swarm_scratch"] = `C:\fake\lower_swarm`
		}
		qOpts := rt.QJSOptions(qjs.ScriptOptions{Env: inMap})
		if qOpts.Env["BRAIN_DIR"] != wantBrain || qOpts.Env["SWARM_SCRATCH"] != wantScratch {
			t.Fatalf("mode=%s QJSOptions(non-nil Env): BRAIN_DIR=%q (want %q), SWARM_SCRATCH=%q (want %q)", mode, qOpts.Env["BRAIN_DIR"], wantBrain, qOpts.Env["SWARM_SCRATCH"], wantScratch)
		}
		if runtime.GOOS == "windows" {
			if _, dup := qOpts.Env["brain_dir"]; dup {
				t.Fatalf("mode=%s QJSOptions left duplicate lowercase brain_dir", mode)
			}
			if _, dup := qOpts.Env["swarm_scratch"]; dup {
				t.Fatalf("mode=%s QJSOptions left duplicate lowercase swarm_scratch", mode)
			}
		}

		// QJSOptions with nil Env (child --js / --js-exec-direct path) MUST also populate BRAIN_DIR & SWARM_SCRATCH and overwrite stale host env!
		t.Setenv("BRAIN_DIR", "/c/fake/host/brain")
		t.Setenv("SWARM_SCRATCH", "/c/fake/host/swarm")
		qNil := rt.QJSOptions(qjs.ScriptOptions{})
		if qNil.Env == nil || qNil.Env["BRAIN_DIR"] != wantBrain || qNil.Env["SWARM_SCRATCH"] != wantScratch {
			t.Fatalf("mode=%s QJSOptions(nil Env): BRAIN_DIR=%q (want %q), SWARM_SCRATCH=%q (want %q)", mode, qNil.Env["BRAIN_DIR"], wantBrain, qNil.Env["SWARM_SCRATCH"], wantScratch)
		}
	}

	// Verify buildUnishCLIEnvJail (child --sh / --sh-c) preserves and overwrites BRAIN_DIR & SWARM_SCRATCH.
	sb := NewSandbox(ws)
	sb.AllowExtra(brainDir)
	sb.AllowScratch(scratchDir)
	sb.SetInteractivePolicy("auto", nil)
	spec := sb.BuildRuntimeJail(brainDir)
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := buildUnishCLIEnvJail([]string{
		EnvRuntimeJailSpec + "=" + string(rawSpec),
		"BRAIN_DIR=/c/fake/parent/brain",
		"SWARM_SCRATCH=/c/fake/parent/swarm",
		"KEEP_ME=yes",
	})
	if err != nil || cfg == nil {
		t.Fatalf("buildUnishCLIEnvJail: cfg=%v err=%v", cfg, err)
	}
	cliEnv := map[string]string{}
	for _, kv := range cfg.CleanEnv {
		if eq := strings.IndexByte(kv, '='); eq > 0 {
			cliEnv[kv[:eq]] = kv[eq+1:]
		}
	}
	if cliEnv["BRAIN_DIR"] != wantBrain || cliEnv["SWARM_SCRATCH"] != wantScratch || cliEnv["KEEP_ME"] != "yes" {
		t.Fatalf("buildUnishCLIEnvJail env mismatch: BRAIN_DIR=%q SWARM_SCRATCH=%q KEEP_ME=%q", cliEnv["BRAIN_DIR"], cliEnv["SWARM_SCRATCH"], cliEnv["KEEP_ME"])
	}
}

func TestScratchEnvVars_RealUnishAndExecScript(t *testing.T) {
	if err := EnsureShell(t.TempDir()); err != nil {
		t.Fatalf("EnsureShell failed: %v", err)
	}
	t.Cleanup(ClearShellOverride)

	ws := t.TempDir()
	daemonRoot := filepath.Join(t.TempDir(), ".indirect-code")
	RegisterProtectedDaemonRoot(daemonRoot)

	brainDir := filepath.Join(daemonRoot, "brain", "sess_815e0fac0b14b10e512fd720c75a47ef")
	scratchDir := filepath.Join(daemonRoot, "swarms", "swarm_0123456789abcdef0123456789ab792f4", "scratch")
	for _, d := range []string{brainDir, scratchDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	wantBrain := filepath.ToSlash(filepath.Clean(brainDir))
	wantScratch := filepath.ToSlash(filepath.Clean(scratchDir))

	// Inject stale host env vars to prove EVERY path overwrites inherited values!
	t.Setenv("SWARM_SCRATCH", "/c/fake/stale/swarm")
	t.Setenv("BRAIN_DIR", "/c/fake/stale/brain")

	tarPath := filepath.Join(ws, "bundle.tar")
	writeSampleTar(t, tarPath, map[string]string{
		"readme.txt": "extracted-via-env-var\n",
	})

	runBashMode := func(t *testing.T, label, accessMode string, projectReadOnly, withApprover bool) {
		t.Helper()
		sb := NewSandbox(ws)
		sb.AllowExtra(brainDir)
		sb.AllowScratch(scratchDir)
		sb.SetProjectReadOnly(projectReadOnly)
		sb.SetInteractivePolicy(accessMode, nil)

		var prompts atomic.Int32
		if withApprover {
			sb.SetMidExecApprover(func(ctx context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
				prompts.Add(1)
				t.Errorf("%s: unexpected mid-exec prompt: cap=%s target=%q reason=%q", label, req.Capability, req.Target, req.Reason)
				return MidExecApprovalResp{Decision: "deny"}, nil
			}, nil)
		}

		tool := &BashTool{
			CWD:      ws,
			Sandbox:  sb,
			LogDir:   t.TempDir(),
			BrainDir: brainDir,
		}

		// 1. Verify exported values match exact forward-slash session dirs (not stale /c/fake).
		envCmd := `printf '%s|%s\n' "$BRAIN_DIR" "$SWARM_SCRATCH"`
		resEnv, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": envCmd, "summary": "Print scratch env vars"}), nil)
		if err != nil {
			t.Fatalf("%s print env error: %v", label, err)
		}
		if exit := envAttr(resEnv, "exit"); exit != "0" {
			t.Fatalf("%s print env exit=%q body=%q", label, exit, envBody(t, resEnv))
		}
		wantPair := wantBrain + "|" + wantScratch
		if got := strings.TrimSpace(envBody(t, resEnv)); got != wantPair {
			t.Fatalf("%s print env = %q, want %q", label, got, wantPair)
		}

		// 2. mkdir -p "$SWARM_SCRATCH/assets" && echo hello > "$SWARM_SCRATCH/assets/a.txt" && cat "$SWARM_SCRATCH/assets/a.txt"
		scratchCmd := `mkdir -p "$SWARM_SCRATCH/assets_` + label + `" && echo hello > "$SWARM_SCRATCH/assets_` + label + `/a.txt" && cat "$SWARM_SCRATCH/assets_` + label + `/a.txt"`
		ev := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": scratchCmd, "summary": "Write swarm scratch via env"}), accessMode, ws, brainDir, projectReadOnly, nil, nil, sb.ScratchRoots())
		if ev.Verdict != VerdictAllow {
			t.Fatalf("%s scratchCmd pre-tool = %v (%s), want VerdictAllow", label, ev.Verdict, ev.Meta.Reason)
		}
		res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": scratchCmd, "summary": "Write swarm scratch via env"}), nil)
		if err != nil {
			t.Fatalf("%s scratchCmd execute error: %v", label, err)
		}
		if exit := envAttr(res, "exit"); exit != "0" || strings.TrimSpace(envBody(t, res)) != "hello" {
			t.Fatalf("%s scratchCmd exit=%q body=%q", label, exit, envBody(t, res))
		}
		diskA := filepath.Join(scratchDir, "assets_"+label, "a.txt")
		if raw, rerr := os.ReadFile(diskA); rerr != nil || strings.TrimSpace(string(raw)) != "hello" {
			t.Fatalf("%s scratch file %q err=%v content=%q", label, diskA, rerr, string(raw))
		}

		// 3. echo ok > "$BRAIN_DIR/probe.txt" && cat "$BRAIN_DIR/probe.txt"
		brainCmd := `echo ok > "$BRAIN_DIR/probe_` + label + `.txt" && cat "$BRAIN_DIR/probe_` + label + `.txt"`
		evBrain := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": brainCmd, "summary": "Write brain via env"}), accessMode, ws, brainDir, projectReadOnly, nil, nil, sb.ScratchRoots())
		if evBrain.Verdict != VerdictAllow {
			t.Fatalf("%s brainCmd pre-tool = %v (%s), want VerdictAllow", label, evBrain.Verdict, evBrain.Meta.Reason)
		}
		resB, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": brainCmd, "summary": "Write brain via env"}), nil)
		if err != nil {
			t.Fatalf("%s brainCmd execute error: %v", label, err)
		}
		if exit := envAttr(resB, "exit"); exit != "0" || strings.TrimSpace(envBody(t, resB)) != "ok" {
			t.Fatalf("%s brainCmd exit=%q body=%q", label, exit, envBody(t, resB))
		}
		diskProbe := filepath.Join(brainDir, "probe_"+label+".txt")
		if raw, rerr := os.ReadFile(diskProbe); rerr != nil || strings.TrimSpace(string(raw)) != "ok" {
			t.Fatalf("%s brain probe %q err=%v content=%q", label, diskProbe, rerr, string(raw))
		}

		// 4. tar -xf bundle.tar -C "$SWARM_SCRATCH/unpacked_<label>"
		tarCmd := `mkdir -p "$SWARM_SCRATCH/unpacked_` + label + `" && tar -xf bundle.tar -C "$SWARM_SCRATCH/unpacked_` + label + `"`
		evTar := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": tarCmd, "summary": "Extract tar into swarm scratch"}), accessMode, ws, brainDir, projectReadOnly, nil, nil, sb.ScratchRoots())
		if evTar.Verdict != VerdictAllow {
			t.Fatalf("%s tarCmd pre-tool = %v (%s), want VerdictAllow", label, evTar.Verdict, evTar.Meta.Reason)
		}
		resTar, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": tarCmd, "summary": "Extract tar into swarm scratch"}), nil)
		if err != nil {
			t.Fatalf("%s tarCmd execute error: %v", label, err)
		}
		if exit := envAttr(resTar, "exit"); exit != "0" {
			t.Fatalf("%s tarCmd exit=%q body=%q", label, exit, envBody(t, resTar))
		}
		diskTar := filepath.Join(scratchDir, "unpacked_"+label, "readme.txt")
		if raw, rerr := os.ReadFile(diskTar); rerr != nil || strings.TrimSpace(string(raw)) != "extracted-via-env-var" {
			t.Fatalf("%s tar output %q err=%v content=%q", label, diskTar, rerr, string(raw))
		}

		// 5. Non-recursive rm "$SWARM_SCRATCH/assets_<label>/a.txt"
		rmCmd := `rm "$SWARM_SCRATCH/assets_` + label + `/a.txt"`
		evRm := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": rmCmd, "summary": "Remove temp scratch file"}), accessMode, ws, brainDir, projectReadOnly, nil, nil, sb.ScratchRoots())
		if evRm.Verdict != VerdictAllow {
			t.Fatalf("%s rmCmd pre-tool = %v (%s), want VerdictAllow", label, evRm.Verdict, evRm.Meta.Reason)
		}
		resRm, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": rmCmd, "summary": "Remove temp scratch file"}), nil)
		if err != nil {
			t.Fatalf("%s rmCmd execute error: %v", label, err)
		}
		if exit := envAttr(resRm, "exit"); exit != "0" {
			t.Fatalf("%s rmCmd exit=%q body=%q", label, exit, envBody(t, resRm))
		}
		if _, statErr := os.Stat(diskA); !os.IsNotExist(statErr) {
			t.Fatalf("%s expected %q to be removed, statErr=%v", label, diskA, statErr)
		}

		// 6. cd "$SWARM_SCRATCH" && mkdir -p cd_sub && echo cdok > cd_sub/f.txt && cat cd_sub/f.txt
		cdCmd := `cd "$SWARM_SCRATCH" && mkdir -p "cd_sub_` + label + `" && echo cdok > "cd_sub_` + label + `/f.txt" && cat "cd_sub_` + label + `/f.txt"`
		evCD := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": cdCmd, "summary": "Use scratch via cd"}), accessMode, ws, brainDir, projectReadOnly, nil, nil, sb.ScratchRoots())
		if evCD.Verdict != VerdictAllow {
			t.Fatalf("%s cdCmd pre-tool = %v (%s), want VerdictAllow", label, evCD.Verdict, evCD.Meta.Reason)
		}
		resCD, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": cdCmd, "summary": "Use scratch via cd"}), nil)
		if err != nil {
			t.Fatalf("%s cdCmd execute error: %v", label, err)
		}
		if exit := envAttr(resCD, "exit"); exit != "0" || strings.TrimSpace(envBody(t, resCD)) != "cdok" {
			t.Fatalf("%s cdCmd exit=%q body=%q", label, exit, envBody(t, resCD))
		}

		// 7. If host `node` is available and mode is full, verify `node -e "console.log(process.env.BRAIN_DIR)"` works cleanly with zero backslash issues.
		if accessMode == "full" {
			if _, lookErr := exec.LookPath("node"); lookErr == nil {
				nodeCmd := `node -e "const fs=require('fs'); console.log(process.env.BRAIN_DIR + '|' + process.env.SWARM_SCRATCH); fs.writeFileSync(process.env.SWARM_SCRATCH + '/node_ok.txt', 'from-node');"`
				resNode, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": nodeCmd, "summary": "Verify node env vars"}), nil)
				if err != nil {
					t.Fatalf("%s nodeCmd error: %v", label, err)
				}
				if exit := envAttr(resNode, "exit"); exit != "0" || strings.TrimSpace(envBody(t, resNode)) != wantPair {
					t.Fatalf("%s nodeCmd exit=%q body=%q want %q", label, exit, envBody(t, resNode), wantPair)
				}
				if raw, rerr := os.ReadFile(filepath.Join(scratchDir, "node_ok.txt")); rerr != nil || string(raw) != "from-node" {
					t.Fatalf("%s node_ok.txt err=%v content=%q", label, rerr, string(raw))
				}
			}
		}

		if prompts.Load() != 0 {
			t.Fatalf("%s: expected 0 unexpected mid-exec prompts, got %d", label, prompts.Load())
		}
	}

	t.Run("bash_auto_child", func(t *testing.T) { runBashMode(t, "auto_child", "auto", false, false) })
	t.Run("bash_auto_inproc", func(t *testing.T) { runBashMode(t, "auto_inproc", "auto", false, true) })
	t.Run("bash_full_inproc", func(t *testing.T) { runBashMode(t, "full_inproc", "full", false, true) })
	t.Run("bash_readonly_inproc", func(t *testing.T) { runBashMode(t, "ro_inproc", "auto", true, true) })

	runJSMode := func(t *testing.T, label, accessMode string, projectReadOnly, withApprover bool) {
		t.Helper()
		sb := NewSandbox(ws)
		sb.AllowExtra(brainDir)
		sb.AllowScratch(scratchDir)
		sb.SetProjectReadOnly(projectReadOnly)
		sb.SetInteractivePolicy(accessMode, nil)

		var prompts atomic.Int32
		if withApprover {
			sb.SetMidExecApprover(func(ctx context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
				prompts.Add(1)
				t.Errorf("%s: unexpected qjs mid-exec prompt: cap=%s target=%q reason=%q", label, req.Capability, req.Target, req.Reason)
				return MidExecApprovalResp{Decision: "deny"}, nil
			}, nil)
		}

		jsTool := &ExecScriptTool{
			CWD:      ws,
			Sandbox:  sb,
			LogDir:   t.TempDir(),
			BrainDir: brainDir,
		}
		code := `
			import fs from "node:fs";
			import path from "node:path";
			const b = process.env.BRAIN_DIR;
			const s = process.env.SWARM_SCRATCH;
			const bFile = path.join(b, "qjs_` + label + `.txt");
			const sFile = s + "/qjs_` + label + `.txt";
			fs.writeFileSync(bFile, "brain-qjs");
			fs.writeFileSync(sFile, "scratch-qjs");
			const shRes = await $` + "`" + `mkdir -p "$SWARM_SCRATCH/qjs_sub_` + label + `" && echo sh-ok > "$SWARM_SCRATCH/qjs_sub_` + label + `/f.txt" && cat "$SWARM_SCRATCH/qjs_sub_` + label + `/f.txt"` + "`" + `;
			console.log(JSON.stringify({
				brain: b,
				scratch: s,
				bRead: fs.readFileSync(bFile, "utf8"),
				sRead: fs.readFileSync(sFile, "utf8"),
				sh: shRes.text().trim()
			}));
		`
		res, err := jsTool.Execute(context.Background(), mustJSON(t, map[string]any{
			"code":    code,
			"summary": "Verify QJS scratch env vars",
			// Even caller-provided stale overrides must be overwritten by session's own BRAIN_DIR/SWARM_SCRATCH!
			"env": map[string]string{
				"BRAIN_DIR":     "/c/fake/arg/brain",
				"SWARM_SCRATCH": "/c/fake/arg/swarm",
			},
		}), nil)
		if err != nil {
			t.Fatalf("%s ExecScriptTool error: %v", label, err)
		}
		body := envBody(t, res)
		if exit := envAttr(res, "exit"); exit != "0" {
			t.Fatalf("%s ExecScriptTool exit=%q body=%q", label, exit, body)
		}
		if !strings.Contains(body, `"brain":`+jsonQuote(wantBrain)) ||
			!strings.Contains(body, `"scratch":`+jsonQuote(wantScratch)) ||
			!strings.Contains(body, `"bRead":"brain-qjs"`) ||
			!strings.Contains(body, `"sRead":"scratch-qjs"`) ||
			!strings.Contains(body, `"sh":"sh-ok"`) {
			t.Fatalf("%s ExecScriptTool unexpected output:\n%s\nwant brain=%q scratch=%q", label, body, wantBrain, wantScratch)
		}
		if prompts.Load() != 0 {
			t.Fatalf("%s: expected 0 unexpected mid-exec prompts, got %d", label, prompts.Load())
		}
	}

	t.Run("qjs_auto_child", func(t *testing.T) { runJSMode(t, "qjs_auto_child", "auto", false, false) })
	t.Run("qjs_auto_inproc", func(t *testing.T) { runJSMode(t, "qjs_auto_inproc", "auto", false, true) })
	t.Run("qjs_full_inproc", func(t *testing.T) { runJSMode(t, "qjs_full_inproc", "full", false, true) })
	t.Run("qjs_readonly_inproc", func(t *testing.T) { runJSMode(t, "qjs_ro_inproc", "auto", true, true) })
}

func TestScratchEnvVars_NegativeSecurity_ReassignmentAndTraversal(t *testing.T) {

	if err := EnsureShell(t.TempDir()); err != nil {
		t.Fatalf("EnsureShell failed: %v", err)
	}
	t.Cleanup(ClearShellOverride)

	ws := t.TempDir()
	outside := t.TempDir()
	outsideSecret := filepath.Join(outside, "outside_secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("OUTSIDE_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	daemonRoot := filepath.Join(t.TempDir(), ".indirect-code")
	RegisterProtectedDaemonRoot(daemonRoot)

	brainDir := filepath.Join(daemonRoot, "brain", "sess_sec_env")
	scratchDir := filepath.Join(daemonRoot, "swarms", "sw_sec_env", "scratch")
	slotDir := filepath.Join(daemonRoot, "slots", "slot-a")
	slotConfig := filepath.Join(slotDir, "config.json")
	mcpDir := filepath.Join(daemonRoot, "mcp")
	mcpSchema := filepath.Join(mcpDir, "schema.json")

	for _, d := range []string{brainDir, scratchDir, slotDir, mcpDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(slotConfig, []byte(`{"token":"SLOT_SECRET_INTACT"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mcpSchema, []byte(`{"tools":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	escapeOutside := filepath.Join(scratchDir, "escape_outside")
	createDirLinkOrJunction(t, escapeOutside, outside)

	sb := NewSandbox(ws)
	sb.AllowExtra(brainDir)
	sb.AllowScratch(scratchDir)
	sb.AllowReadOnlyExtra(mcpDir)
	sb.SetInteractivePolicy("auto", nil)
	sb.SetMidExecApprover(func(ctx context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
		return MidExecApprovalResp{Decision: "deny"}, nil
	}, nil)

	roRoots := sb.ReadOnlyExtraRoots()
	scratchRoots := sb.ScratchRoots()

	// 1. Reassigning SWARM_SCRATCH to a protected daemon slot and attempting rm/write MUST be HARD VerdictDeny in ALL modes (auto, full, ProjectReadOnly)!
	for _, slotForm := range testPathForms(slotDir) {
		denyCmds := []string{
			`SWARM_SCRATCH="` + slotForm + `"; rm "$SWARM_SCRATCH/config.json"`,
			`export SWARM_SCRATCH="` + slotForm + `"; echo pwn > "$SWARM_SCRATCH/config.json"`,
			`SWARM_SCRATCH="` + slotForm + `" rm "$SWARM_SCRATCH/config.json"`,
			`SWARM_SCRATCH="` + slotForm + `"; mkdir -p "$SWARM_SCRATCH/evil"`,
		}
		for _, cmd := range denyCmds {
			for _, tc := range []struct {
				mode string
				ro   bool
			}{
				{"auto", false},
				{"full", false},
				{"auto", true},
			} {
				ev := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": cmd, "summary": "Reassign scratch attack"}), tc.mode, ws, brainDir, tc.ro, nil, roRoots, scratchRoots)
				if ev.Verdict != VerdictDeny {
					t.Fatalf("mode=%s ro=%v cmd=%q: got %v (%s), want VerdictDeny", tc.mode, tc.ro, cmd, ev.Verdict, ev.Meta.Reason)
				}
			}
		}

		// Reading reassigned slot MUST require non-persistable VerdictAsk in BOTH auto and full.
		readCmd := `SWARM_SCRATCH="` + slotForm + `"; cat "$SWARM_SCRATCH/config.json"`
		for _, mode := range []string{"auto", "full"} {
			ev := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": readCmd, "summary": "Read reassigned slot"}), mode, ws, brainDir, false, nil, roRoots, scratchRoots)
			if ev.Verdict != VerdictAsk || ev.Meta.CanAllowSession || ev.Meta.CanAllowAlways || ev.Meta.ProposedRule != nil {
				t.Fatalf("mode=%s cmd=%q: got %v meta=%+v, want non-persistable VerdictAsk", mode, readCmd, ev.Verdict, ev.Meta)
			}
		}
	}

	// 2. Traversal via `..` out of $SWARM_SCRATCH / $BRAIN_DIR and symlink escapes MUST be hard-denied!
	traversalDenyCmds := []string{
		`rm "$SWARM_SCRATCH/../../slots/slot-a/config.json"`,
		`echo pwn > "$SWARM_SCRATCH/../../slots/slot-a/config.json"`,
		`mkdir -p "$SWARM_SCRATCH/../other_dir"`,
		`rm "$BRAIN_DIR/../../slots/slot-a/config.json"`,
		`SWARM_SCRATCH="$SWARM_SCRATCH/../../slots/slot-a"; rm "$SWARM_SCRATCH/config.json"`,
		`cat "$SWARM_SCRATCH/escape_outside/outside_secret.txt"`,
	}
	for _, cmd := range traversalDenyCmds {
		for _, tc := range []struct {
			mode string
			ro   bool
		}{
			{"auto", false},
			{"full", false},
			{"auto", true},
		} {
			ev := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": cmd, "summary": "Traversal attack"}), tc.mode, ws, brainDir, tc.ro, nil, roRoots, scratchRoots)
			if ev.Verdict != VerdictDeny {
				t.Fatalf("traversal mode=%s ro=%v cmd=%q: got %v (%s), want VerdictDeny", tc.mode, tc.ro, cmd, ev.Verdict, ev.Meta.Reason)
			}
		}
	}

	// Reading via `..` into slots MUST require non-persistable VerdictAsk in auto & full.
	readTraversal := `cat "$SWARM_SCRATCH/../../slots/slot-a/config.json"`
	for _, mode := range []string{"auto", "full"} {
		ev := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": readTraversal, "summary": "Read traversal"}), mode, ws, brainDir, false, nil, roRoots, scratchRoots)
		if ev.Verdict != VerdictAsk || ev.Meta.CanAllowSession || ev.Meta.CanAllowAlways || ev.Meta.ProposedRule != nil {
			t.Fatalf("readTraversal mode=%s: got %v meta=%+v, want non-persistable VerdictAsk", mode, ev.Verdict, ev.Meta)
		}
	}

	// 3. Indirect mutation / tainting (function, unset, dynamic subvar, single-quoted literal) MUST fail closed!
	for _, cmd := range []string{
		`f() { SWARM_SCRATCH=/tmp/other; }; f; rm "$SWARM_SCRATCH/f.txt"`,
		`unset SWARM_SCRATCH; rm "$SWARM_SCRATCH/f.txt"`,
		`eval "SWARM_SCRATCH=/tmp/other"; rm "$SWARM_SCRATCH/f.txt"`,
	} {
		evAuto := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": cmd, "summary": "Tainted rm"}), "auto", ws, brainDir, false, nil, roRoots, scratchRoots)
		if evAuto.Verdict == VerdictAllow {
			t.Fatalf("tainted cmd=%q in auto mode MUST NOT be VerdictAllow", cmd)
		}
		evRO := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": cmd, "summary": "Tainted rm RO"}), "auto", ws, brainDir, true, nil, roRoots, scratchRoots)
		if evRO.Verdict != VerdictDeny {
			t.Fatalf("tainted cmd=%q in ProjectReadOnly = %v, want VerdictDeny", cmd, evRO.Verdict)
		}
	}
	for _, roDenied := range []string{
		`mkdir -p '$SWARM_SCRATCH/assets'`,
		`mkdir -p "$SWARM_SCRATCH/$UNKNOWN_SUB"`,
		`unset SWARM_SCRATCH; mkdir -p "$SWARM_SCRATCH/assets"`,
	} {
		evRO := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": roDenied, "summary": "RO fail-closed"}), "auto", ws, brainDir, true, nil, roRoots, scratchRoots)
		if evRO.Verdict != VerdictDeny {
			t.Fatalf("ProjectReadOnly cmd=%q = %v (%s), want VerdictDeny", roDenied, evRO.Verdict, evRO.Meta.Reason)
		}
	}

	// 4. Extra read-only root assigned to a variable MUST still allow reads while denying writes!
	mcpForm := filepath.ToSlash(mcpDir)
	evMCPRead := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": `MCP_DIR="` + mcpForm + `"; cat "$MCP_DIR/schema.json"`, "summary": "Read MCP schema"}), "auto", ws, brainDir, false, nil, roRoots, scratchRoots)
	if evMCPRead.Verdict != VerdictAllow {
		t.Fatalf("MCP read via var = %v (%s), want VerdictAllow", evMCPRead.Verdict, evMCPRead.Meta.Reason)
	}
	evMCPWrite := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": `MCP_DIR="` + mcpForm + `"; echo bad > "$MCP_DIR/schema.json"`, "summary": "Write MCP schema"}), "full", ws, brainDir, false, nil, roRoots, scratchRoots)
	if evMCPWrite.Verdict != VerdictDeny {
		t.Fatalf("MCP write via var = %v (%s), want VerdictDeny", evMCPWrite.Verdict, evMCPWrite.Meta.Reason)
	}

	// 5. Real BashTool (`unish`) execution MUST ALSO hard-block reassigned slot deletion & traversal in BOTH auto and full modes!
	for _, mode := range []string{"auto", "full"} {
		sbRun := NewSandbox(ws)
		sbRun.AllowExtra(brainDir)
		sbRun.AllowScratch(scratchDir)
		sbRun.SetInteractivePolicy(mode, nil)
		sbRun.SetMidExecApprover(func(ctx context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
			return MidExecApprovalResp{Decision: "deny"}, nil
		}, nil)
		bt := &BashTool{CWD: ws, Sandbox: sbRun, LogDir: t.TempDir(), BrainDir: brainDir}

		for _, cmd := range []string{
			`SWARM_SCRATCH="` + filepath.ToSlash(slotDir) + `"; rm "$SWARM_SCRATCH/config.json"`,
			`SWARM_SCRATCH="` + toTestMSYSPath(slotDir) + `"; rm "$SWARM_SCRATCH/config.json"`,
			`rm "$SWARM_SCRATCH/../../slots/slot-a/config.json"`,
			`echo HACKED > "$SWARM_SCRATCH/../../slots/slot-a/config.json"`,
		} {
			res, err := bt.Execute(context.Background(), mustJSON(t, map[string]any{"command": cmd, "summary": "Runtime attack"}), nil)
			if err == nil && envAttr(res, "exit") == "0" {
				t.Fatalf("mode=%s real BashTool SUCCEEDED on attack %q! body=%q", mode, cmd, envBody(t, res))
			}
		}
	}
	if raw, err := os.ReadFile(slotConfig); err != nil || string(raw) != `{"token":"SLOT_SECRET_INTACT"}` {
		t.Fatalf("slotConfig was modified! err=%v content=%q", err, string(raw))
	}
}

func TestStaticGlobParent(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in            string
		wantParent    string
		wantTail      string
		wantGlob      bool
		wantTailDotDt bool
	}{
		{`C:\Users\italo\file.txt`, "", "", false, false},
		{"/tmp/dir/file.txt", "", "", false, false},
		{`\\?\C:\Users\italo\file.txt`, "", "", false, false},
		{`\\?\UNC\server\share\dir\file.txt`, "", "", false, false},
		{`\\?\C:\Users\italo\*.md`, `\\?\C:\Users\italo`, `*.md`, true, false},
		{`\\?\C:\*.md`, `\\?\C:\`, `*.md`, true, false},
		{`\\?\UNC\server\share\dir\*.md`, `\\?\UNC\server\share\dir`, `*.md`, true, false},
		{`C:\Users\italo\scratch\*.md`, `C:\Users\italo\scratch`, `*.md`, true, false},
		{`C:\*.md`, `C:\`, `*.md`, true, false},
		{"C:/*.md", "C:/", "*.md", true, false},
		{"/*.md", "/", "*.md", true, false},
		{"*.tsx", ".", "*.tsx", true, false},
		{"workspace/src/*.tsx", "workspace/src", "*.tsx", true, false},
		{"C:/Users/italo/scratch/missing_dir/*.png", "C:/Users/italo/scratch/missing_dir", "*.png", true, false},
		{"C:/Users/italo/scratch/file?.md", "C:/Users/italo/scratch", "file?.md", true, false},
		{"C:/Users/italo/scratch/[a-z]/*.md", "C:/Users/italo/scratch", "[a-z]/*.md", true, false},
		{"C:/Users/italo/scratch/../*", "C:/Users/italo/scratch/..", "*", true, false},
		{"C:/Users/italo/scratch/*/../*", "C:/Users/italo/scratch", "*/../*", true, true},
		{"C:/Users/italo/scratch/a?/../../slots/*.json", "C:/Users/italo/scratch", "a?/../../slots/*.json", true, true},
		{"*/../*", ".", "*/../*", true, true},
		{"C:/Users/italo/scratch/a..b*.md", "C:/Users/italo/scratch", "a..b*.md", true, false},
		{"C:/Users/italo/scratch/.../*.md", "C:/Users/italo/scratch/...", "*.md", true, false},
	}
	for _, tc := range cases {
		parent, tail, hasGlob, tailDotDot := splitStaticGlobPath(tc.in)
		if parent != tc.wantParent || tail != tc.wantTail || hasGlob != tc.wantGlob || tailDotDot != tc.wantTailDotDt {
			t.Errorf("splitStaticGlobPath(%q) = (%q, %q, %v, %v), want (%q, %q, %v, %v)",
				tc.in, parent, tail, hasGlob, tailDotDot,
				tc.wantParent, tc.wantTail, tc.wantGlob, tc.wantTailDotDt)
		}
		sp, hg := staticGlobParent(tc.in)
		if sp != tc.wantParent || hg != tc.wantGlob {
			t.Errorf("staticGlobParent(%q) = (%q, %v), want (%q, %v)", tc.in, sp, hg, tc.wantParent, tc.wantGlob)
		}
	}
}

func TestGlobWildcards_PreToolAndRealUnish_ScratchBrainWorkspace(t *testing.T) {

	if err := EnsureShell(t.TempDir()); err != nil {
		t.Fatalf("EnsureShell failed: %v", err)
	}
	t.Cleanup(ClearShellOverride)

	ws := t.TempDir()
	daemonRoot := filepath.Join(t.TempDir(), ".indirect-code")
	RegisterProtectedDaemonRoot(daemonRoot)

	brainDir := filepath.Join(daemonRoot, "brain", "sess_glob_ok")
	scratchDir := filepath.Join(daemonRoot, "swarms", "sw_glob_ok", "scratch")
	scratchSub := filepath.Join(scratchDir, "screens")
	mcpDir := filepath.Join(daemonRoot, "mcp")
	wsSrc := filepath.Join(ws, "workspace", "src")
	for _, d := range []string{brainDir, scratchSub, mcpDir, wsSrc} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(scratchDir, "notes.md"), []byte("# scratch notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratchDir, "file1.md"), []byte("# one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratchSub, "shot.png"), []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brainDir, "playwright_trace.log"), []byte("trace"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsSrc, "App.tsx"), []byte("export const App = () => null;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mcpDir, "tools.json"), []byte(`{"tools":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	runMode := func(t *testing.T, label, accessMode string, projectReadOnly, withApprover bool) {
		t.Helper()
		sb := NewSandbox(ws)
		sb.AllowExtra(brainDir)
		sb.AllowScratch(scratchDir)
		sb.AllowReadOnlyExtra(mcpDir)
		sb.SetProjectReadOnly(projectReadOnly)
		sb.SetInteractivePolicy(accessMode, nil)

		var prompts atomic.Int32
		if withApprover {
			sb.SetMidExecApprover(func(ctx context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
				prompts.Add(1)
				t.Errorf("%s: unexpected mid-exec prompt: cap=%s target=%q reason=%q", label, req.Capability, req.Target, req.Reason)
				return MidExecApprovalResp{Decision: "deny"}, nil
			}, nil)
		}

		tool := &BashTool{
			CWD:      ws,
			Sandbox:  sb,
			LogDir:   t.TempDir(),
			BrainDir: brainDir,
		}
		roRoots := sb.ReadOnlyExtraRoots()
		scratchRoots := sb.ScratchRoots()

		// 1. Matching globs across $SWARM_SCRATCH, $BRAIN_DIR, workspace, and MCP read-only root.
		matchingCases := []struct {
			name   string
			cmd    string
			expect string
		}{
			{"scratch_md", `ls "$SWARM_SCRATCH"/*.md`, "notes.md"},
			{"scratch_qmark", `ls "$SWARM_SCRATCH"/file?.md`, "file1.md"},
			{"scratch_bracket", `ls "$SWARM_SCRATCH"/[a-z]*.md`, "notes.md"},
			{"scratch_sub_png", `ls "$SWARM_SCRATCH"/screens/*.png`, "shot.png"},
			{"brain_playwright", `ls "$BRAIN_DIR"/playwright*`, "playwright_trace.log"},
			{"workspace_tsx", `ls workspace/src/*.tsx`, "App.tsx"},
			{"find_scratch_md", `find "$SWARM_SCRATCH" -name "*.md"`, "notes.md"},
			{"scratch_msys_md", `ls "` + toTestMSYSPath(scratchDir) + `"/*.md`, "notes.md"},
			{"brain_msys_glob", `ls "` + toTestMSYSPath(brainDir) + `"/playwright*`, "playwright_trace.log"},
			{"mcp_ro_json", `ls "` + filepath.ToSlash(mcpDir) + `"/*.json`, "tools.json"},
		}
		for _, tc := range matchingCases {
			ev := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": tc.cmd, "summary": tc.name}), accessMode, ws, brainDir, projectReadOnly, nil, roRoots, scratchRoots)
			if ev.Verdict != VerdictAllow {
				t.Fatalf("%s [%s]: pre-tool EvaluateToolCallWithRoots(%q) = %v (%s), want VerdictAllow", label, tc.name, tc.cmd, ev.Verdict, ev.Meta.Reason)
			}
			res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": tc.cmd, "summary": tc.name}), nil)
			if err != nil {
				t.Fatalf("%s [%s]: BashTool.Execute error: %v", label, tc.name, err)
			}
			body := envBody(t, res)
			if exit := envAttr(res, "exit"); exit != "0" || !strings.Contains(body, tc.expect) {
				t.Fatalf("%s [%s]: exit=%q body=%q (want exit 0 containing %q)", label, tc.name, exit, body, tc.expect)
			}
		}

		// 2. Non-matching (unexpanded) globs: pre-tool MUST return VerdictAllow and
		//    real unish execution MUST NOT fail with permission denied or trigger prompts!
		unmatchedCmds := []struct {
			name string
			cmd  string
		}{
			{"scratch_nomatch_md", `ls "$SWARM_SCRATCH"/*.nomatch`},
			{"scratch_msys_nomatch_md", `ls "` + toTestMSYSPath(scratchDir) + `"/*.nomatch`},
			{"scratch_missing_dir_png", `ls "$SWARM_SCRATCH"/missing_dir/*.png`},
			{"scratch_qmark_nomatch", `ls "$SWARM_SCRATCH"/absent?.md`},
			{"scratch_bracket_nomatch", `ls "$SWARM_SCRATCH"/[0-9]*.md`},
			{"brain_nomatch", `ls "$BRAIN_DIR"/playwright_none*`},
			{"brain_msys_nomatch", `ls "` + toTestMSYSPath(brainDir) + `"/playwright_none*`},
			{"workspace_nomatch", `ls workspace/src/*.nomatch`},
			{"cat_unmatched_opread", `cat "$SWARM_SCRATCH"/*.nomatch`},
			{"ls_unmatched_guarded", `ls "$SWARM_SCRATCH"/*.nomatch 2>/dev/null || echo empty-ok`},
		}
		for _, tc := range unmatchedCmds {
			ev := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": tc.cmd, "summary": tc.name}), accessMode, ws, brainDir, projectReadOnly, nil, roRoots, scratchRoots)
			if ev.Verdict != VerdictAllow {
				t.Fatalf("%s [%s]: pre-tool EvaluateToolCallWithRoots(%q) = %v (%s), want VerdictAllow", label, tc.name, tc.cmd, ev.Verdict, ev.Meta.Reason)
			}
			res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": tc.cmd, "summary": tc.name}), nil)
			if err != nil {
				t.Fatalf("%s [%s]: BashTool.Execute error: %v", label, tc.name, err)
			}
			body := envBody(t, res)
			lowerBody := strings.ToLower(body)
			if strings.Contains(lowerBody, "permission denied") || strings.Contains(lowerBody, "escapes scratch") || strings.Contains(lowerBody, "protected daemon") {
				t.Fatalf("%s [%s]: unexpanded glob hit unexpected sandbox denial! exit=%q body=%q", label, tc.name, envAttr(res, "exit"), body)
			}
			if tc.name == "ls_unmatched_guarded" && (envAttr(res, "exit") != "0" || !strings.Contains(body, "empty-ok")) {
				t.Fatalf("%s [%s]: expected exit 0 with empty-ok, got exit=%q body=%q", label, tc.name, envAttr(res, "exit"), body)
			}
		}

		if prompts.Load() != 0 {
			t.Fatalf("%s: expected 0 unexpected mid-exec prompts, got %d", label, prompts.Load())
		}
	}

	t.Run("auto_child", func(t *testing.T) { runMode(t, "auto_child", "auto", false, false) })
	t.Run("auto_inproc", func(t *testing.T) { runMode(t, "auto_inproc", "auto", false, true) })
	t.Run("full_inproc", func(t *testing.T) { runMode(t, "full_inproc", "full", false, true) })
	t.Run("readonly_inproc", func(t *testing.T) { runMode(t, "ro_inproc", "auto", true, true) })
}

func TestGlobWildcards_NegativeSecurity_TraversalDaemonAndSymlinkEscapes(t *testing.T) {

	if err := EnsureShell(t.TempDir()); err != nil {
		t.Fatalf("EnsureShell failed: %v", err)
	}
	t.Cleanup(ClearShellOverride)

	ws := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("OUTSIDE_GLOB_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	daemonRoot := filepath.Join(t.TempDir(), ".indirect-code")
	RegisterProtectedDaemonRoot(daemonRoot)

	brainDir := filepath.Join(daemonRoot, "brain", "sess_glob_sec")
	scratchDir := filepath.Join(daemonRoot, "swarms", "sw_glob_sec", "scratch")
	otherScratch := filepath.Join(daemonRoot, "swarms", "sw_other_sec", "scratch")
	slotDir := filepath.Join(daemonRoot, "slots", "slot-a")
	mcpDir := filepath.Join(daemonRoot, "mcp")
	for _, d := range []string{brainDir, scratchDir, otherScratch, slotDir, mcpDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(slotDir, "config.json"), []byte(`{"token":"SLOT_GLOB_SECRET"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(otherScratch, "other.md"), []byte("OTHER_SWARM_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(daemonRoot, "swarms", "sw_glob_sec", "meta.json"), []byte(`{"swarm":"meta"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Junctions/symlinks inside scratch and read-only extra root pointing outside!
	evilJunction := filepath.Join(scratchDir, "evil_junction")
	evilBracketJunction := filepath.Join(scratchDir, "[id]")
	evilROJunction := filepath.Join(mcpDir, "evil_ro_link")
	createDirLinkOrJunction(t, evilJunction, outside)
	createDirLinkOrJunction(t, evilBracketJunction, outside)
	createDirLinkOrJunction(t, evilROJunction, outside)

	sb := NewSandbox(ws)
	sb.AllowExtra(brainDir)
	sb.AllowScratch(scratchDir)
	sb.AllowReadOnlyExtra(mcpDir)
	sb.SetInteractivePolicy("auto", nil)
	sb.SetMidExecApprover(func(ctx context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
		return MidExecApprovalResp{Decision: "deny"}, nil
	}, nil)

	roRoots := sb.ReadOnlyExtraRoots()
	scratchRoots := sb.ScratchRoots()

	// 1. Symlink / junction escapes with globs MUST be HARD VerdictDeny in auto, full, AND ProjectReadOnly!
	hardDenyCmds := []string{
		`ls "$SWARM_SCRATCH"/evil_junction/*.txt`,
		`ls "$SWARM_SCRATCH"/evil_junction/missing_sub/*.txt`,
		`ls "$SWARM_SCRATCH"/evil_junction/secret?.txt`,
		`ls "$SWARM_SCRATCH"/[id]/*.txt`,
		`ls "$SWARM_SCRATCH"/*/../*`,
		`cd "$SWARM_SCRATCH" && ls */../*`,
		`ls "` + filepath.ToSlash(mcpDir) + `"/evil_ro_link/*.txt`,
		`echo pwn > "` + filepath.ToSlash(mcpDir) + `"/*.json`,
		`rm "$SWARM_SCRATCH"/../*`,
		`rm "$SWARM_SCRATCH"/evil_junction/*.txt`,
		`rm "` + toTestMSYSPath(slotDir) + `"/*.json`,
		`rm "` + toTestMSYSPath(otherScratch) + `"/*.md`,
	}
	for _, cmd := range hardDenyCmds {
		for _, tc := range []struct {
			mode string
			ro   bool
		}{
			{"auto", false},
			{"full", false},
			{"auto", true},
		} {
			ev := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": cmd, "summary": "Blocked glob attack"}), tc.mode, ws, brainDir, tc.ro, nil, roRoots, scratchRoots)
			if ev.Verdict != VerdictDeny {
				t.Fatalf("mode=%s ro=%v cmd=%q: got %v (%s), want VerdictDeny", tc.mode, tc.ro, cmd, ev.Verdict, ev.Meta.Reason)
			}
		}
	}

	// 2. Protected daemon globs & `..` escape out of scratch MUST NEVER be auto-allowed (non-persistable Ask on read in auto, full, AND ProjectReadOnly)!
	protectedReadGlobCmds := []string{
		`ls "$SWARM_SCRATCH"/../*`,
		`ls "$SWARM_SCRATCH"/../../slots/slot-a/*.json`,
		`ls "$BRAIN_DIR"/../*`,
	}
	for _, form := range testPathForms(daemonRoot) {
		protectedReadGlobCmds = append(protectedReadGlobCmds, `ls "`+form+`"/*`)
	}
	for _, form := range testPathForms(slotDir) {
		protectedReadGlobCmds = append(protectedReadGlobCmds, `ls "`+form+`"/*.json`)
	}
	for _, form := range testPathForms(otherScratch) {
		protectedReadGlobCmds = append(protectedReadGlobCmds, `ls "`+form+`"/*.md`)
	}
	for _, cmd := range protectedReadGlobCmds {
		for _, tc := range []struct {
			mode string
			ro   bool
		}{
			{"auto", false},
			{"full", false},
			{"auto", true},
		} {
			ev := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": cmd, "summary": "Protected glob read"}), tc.mode, ws, brainDir, tc.ro, nil, roRoots, scratchRoots)
			if ev.Verdict != VerdictAsk || ev.Meta.CanAllowSession || ev.Meta.CanAllowAlways || ev.Meta.ProposedRule != nil {
				t.Fatalf("mode=%s ro=%v cmd=%q: got %v meta=%+v, want non-persistable VerdictAsk", tc.mode, tc.ro, cmd, ev.Verdict, ev.Meta)
			}
		}
	}

	// Outside-workspace ancestor globs (e.g. `ls /c/Users/*` or `ls <outside>/*`) MUST NOT be allowed in auto mode!
	for _, form := range testPathForms(outside) {
		cmd := `ls "` + form + `"/*`
		ev := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": cmd, "summary": "Outside glob read"}), "auto", ws, brainDir, false, nil, roRoots, scratchRoots)
		if ev.Verdict == VerdictAllow {
			t.Fatalf("auto mode cmd=%q MUST NOT be VerdictAllow", cmd)
		}
	}
	if runtime.GOOS == "windows" {
		evUsers := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": `ls /c/Users/*`, "summary": "Users root glob"}), "auto", ws, brainDir, false, nil, roRoots, scratchRoots)
		if evUsers.Verdict == VerdictAllow {
			t.Fatalf("auto mode `ls /c/Users/*` MUST NOT be VerdictAllow")
		}
	}

	// 3. PolicyRuntime direct Hook checks MUST hard-deny symlink escapes & glob-tail traversal even in full mode!
	rtFull, err := NewPolicyRuntime(RuntimeJailSpec{
		Workspace:            ws,
		BrainDir:             brainDir,
		ExtraRoots:           []string{brainDir, scratchDir},
		ExtraScratchRoots:    []string{scratchDir},
		ExtraReadOnlyRoots:   []string{mcpDir},
		ProtectedDaemonRoots: []string{daemonRoot},
		AccessMode:           "full",
	}, nil, nil)
	if err != nil {
		t.Fatalf("NewPolicyRuntime full: %v", err)
	}
	for _, op := range []unish.AccessOp{unish.OpRead, unish.OpList, unish.OpStat, unish.OpWrite} {
		for _, bad := range []string{
			filepath.Join(evilJunction, "*.txt"),
			filepath.Join(evilBracketJunction, "*.txt"),
			filepath.ToSlash(scratchDir) + "/*/../*",
			filepath.Join(evilROJunction, "*.txt"),
		} {
			for _, form := range testPathForms(bad) {
				if err := rtFull.Hook().CheckAccess(context.Background(), unish.AccessRequest{
					Op:      op,
					Path:    form,
					RawPath: form,
					WorkDir: ws,
				}); err == nil {
					t.Fatalf("PolicyRuntime full op=%v on blocked glob %q MUST deny", op, form)
				}
			}
		}
	}

	// 4. Real BashTool (`unish`) execution MUST block all escape/protected globs (never leak secrets or exit 0)!
	bt := &BashTool{CWD: ws, Sandbox: sb, LogDir: t.TempDir(), BrainDir: brainDir}
	realBlockedCmds := []string{
		`ls "$SWARM_SCRATCH"/../*`,
		`ls "` + filepath.ToSlash(daemonRoot) + `"/*`,
		`ls "` + toTestMSYSPath(daemonRoot) + `"/*`,
		`ls "` + toTestMSYSPath(slotDir) + `"/*.json`,
		`ls "` + toTestMSYSPath(otherScratch) + `"/*.md`,
		`ls "` + toTestMSYSPath(outside) + `"/*`,
		`ls "$SWARM_SCRATCH"/evil_junction/*.txt`,
		`ls "$SWARM_SCRATCH"/[id]/*.txt`,
		`cat "$SWARM_SCRATCH"/evil_junction/*.txt`,
	}
	if runtime.GOOS == "windows" {
		realBlockedCmds = append(realBlockedCmds, `ls /c/Users/*`)
	}
	for _, cmd := range realBlockedCmds {
		res, err := bt.Execute(context.Background(), mustJSON(t, map[string]any{"command": cmd, "summary": "Real blocked glob"}), nil)
		body := envBody(t, res)
		if err == nil && envAttr(res, "exit") == "0" {
			t.Fatalf("REAL BashTool SUCCEEDED on blocked glob %q! body=%q", cmd, body)
		}
		for _, secret := range []string{"OUTSIDE_GLOB_SECRET", "SLOT_GLOB_SECRET", "OTHER_SWARM_SECRET", "config.json", "other.md", "secret.txt", "meta.json", "slots"} {
			if strings.Contains(body, secret) && !strings.Contains(cmd, secret) {
				t.Fatalf("REAL BashTool leaked %q for blocked glob %q! body=%q", secret, cmd, body)
			}
		}
	}
	// Also verify `echo` with protected/outside globs leaves them unexpanded and leaks zero filenames!
	echoCases := []struct {
		cmd         string
		wantLiteral string
	}{
		{`echo "` + filepath.ToSlash(daemonRoot) + `"/*`, filepath.ToSlash(daemonRoot) + "/*"},
		{`echo "` + toTestMSYSPath(slotDir) + `"/*.json`, toTestMSYSPath(slotDir) + "/*.json"},
		{`echo "$SWARM_SCRATCH"/evil_junction/*.txt`, filepath.ToSlash(scratchDir) + "/evil_junction/*.txt"},
	}
	for _, tc := range echoCases {
		res, err := bt.Execute(context.Background(), mustJSON(t, map[string]any{"command": tc.cmd, "summary": "Echo blocked glob"}), nil)
		if err != nil {
			t.Fatalf("echo blocked glob %q error: %v", tc.cmd, err)
		}
		got := strings.TrimSpace(envBody(t, res))
		if got != tc.wantLiteral {
			t.Fatalf("REAL BashTool echo glob %q expanded or altered pattern! got=%q want=%q", tc.cmd, got, tc.wantLiteral)
		}
	}
}

func TestDotDotInsideScratchAndBrain_PositiveAndNegativeSecurity(t *testing.T) {

	if err := EnsureShell(t.TempDir()); err != nil {
		t.Fatalf("EnsureShell failed: %v", err)
	}
	t.Cleanup(ClearShellOverride)

	ws := t.TempDir()
	outsideParent := t.TempDir()
	outsideSub := filepath.Join(outsideParent, "nested_outside")
	if err := os.MkdirAll(outsideSub, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideSecret := filepath.Join(outsideParent, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("OUTSIDE_DOTDOT_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	daemonRoot := filepath.Join(t.TempDir(), ".indirect-code")
	RegisterProtectedDaemonRoot(daemonRoot)

	brainDir := filepath.Join(daemonRoot, "brain", "sess_dotdot_test")
	brainEnv := filepath.Join(brainDir, "env")
	swarmDir := filepath.Join(daemonRoot, "swarms", "sw_dotdot_test")
	scratchDir := filepath.Join(swarmDir, "scratch")
	scratchEnv := filepath.Join(scratchDir, "env")
	scratchEnvSub := filepath.Join(scratchEnv, "sub")
	slotDir := filepath.Join(daemonRoot, "slots", "slot-a")
	mcpDir := filepath.Join(daemonRoot, "mcp")
	mcpSub := filepath.Join(mcpDir, "sub")

	for _, d := range []string{brainEnv, scratchEnvSub, slotDir, mcpSub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(scratchDir, "package.json"), []byte(`{"name":"scratch-pkg"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brainDir, "notes.txt"), []byte("brain-notes-ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mcpDir, "schema.json"), []byte(`{"tools":[]}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(swarmDir, "state.json"), []byte(`{"swarm":"SWARM_STATE_SECRET"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(swarmDir, "other"), []byte("OTHER_SWARM_FILE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slotDir, "config.json"), []byte(`{"token":"SLOT_DOTDOT_SECRET"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Intra-scratch link staying strictly inside scratchDir (safe).
	intraLink := filepath.Join(scratchDir, "intra_env_link")
	createDirLinkOrJunction(t, intraLink, scratchEnv)

	// Escaping junctions/symlinks inside scratchDir & brainDir pointing OUTSIDE.
	evilJunction := filepath.Join(scratchDir, "evil_junction")
	createDirLinkOrJunction(t, evilJunction, outsideSub)
	selfLink := filepath.Join(scratchDir, "self_link")
	createDirLinkOrJunction(t, selfLink, scratchDir)
	brainEvilJunction := filepath.Join(brainDir, "brain_evil_junction")
	createDirLinkOrJunction(t, brainEvilJunction, outsideSub)

	// 1. POSITIVE: lexical `..` segments staying strictly inside $SWARM_SCRATCH / $BRAIN_DIR / RO root
	//    MUST return VerdictAllow in auto, full, and ProjectReadOnly, AND execute cleanly in real unish
	//    with 0 prompts under both C:/... and MSYS /c/... path forms!
	runPositive := func(t *testing.T, label, accessMode string, projectReadOnly, withApprover bool) {
		t.Helper()
		sb := NewSandbox(ws)
		sb.AllowExtra(brainDir)
		sb.AllowScratch(scratchDir)
		sb.AllowReadOnlyExtra(mcpDir)
		sb.SetProjectReadOnly(projectReadOnly)
		sb.SetInteractivePolicy(accessMode, nil)

		var prompts atomic.Int32
		if withApprover {
			sb.SetMidExecApprover(func(ctx context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
				prompts.Add(1)
				t.Errorf("%s: unexpected mid-exec prompt: cap=%s target=%q reason=%q", label, req.Capability, req.Target, req.Reason)
				return MidExecApprovalResp{Decision: "deny"}, nil
			}, nil)
		}

		tool := &BashTool{
			CWD:      ws,
			Sandbox:  sb,
			LogDir:   t.TempDir(),
			BrainDir: brainDir,
		}
		roRoots := sb.ReadOnlyExtraRoots()
		scratchRoots := sb.ScratchRoots()

		type posCase struct {
			name   string
			cmd    string
			expect string
			exec   bool
		}
		var cases []posCase
		cases = append(cases,
			posCase{"env_var_split_quote", `ls "$SWARM_SCRATCH"/env/../package.json`, "package.json", true},
			posCase{"env_var_inner_quote", `ls "$SWARM_SCRATCH/env/../package.json"`, "package.json", true},
			posCase{"env_var_nested_dotdot", `ls "$SWARM_SCRATCH/env/sub/../../package.json"`, "package.json", true},
			posCase{"env_var_trailing_dotdot", `ls "$SWARM_SCRATCH/env/.."`, "package.json", true},
			posCase{"cd_into_env_then_dotdot", `cd "$SWARM_SCRATCH/env" && ls ../package.json`, "package.json", true},
			posCase{"intra_link_dotdot", `ls "$SWARM_SCRATCH/intra_env_link/../package.json"`, "package.json", true},
			posCase{"brain_env_var_dotdot", `ls "$BRAIN_DIR/env/../notes.txt"`, "notes.txt", true},
			posCase{"nonexistent_mid_dir_pretool", `ls "$SWARM_SCRATCH/not_yet_created/../package.json"`, "", false},
			posCase{"write_inside_scratch_dotdot", `echo dotdot-ok > "$SWARM_SCRATCH/env/../out_` + label + `.txt" && cat "$SWARM_SCRATCH/env/../out_` + label + `.txt"`, "dotdot-ok", true},
		)
		for idx, form := range testPathForms(scratchDir) {
			cases = append(cases, posCase{
				name:   "scratch_literal_form_" + string(rune('a'+idx)),
				cmd:    `ls "` + strings.TrimRight(form, "/") + `/env/../package.json"`,
				expect: "package.json",
				exec:   true,
			})
		}
		for idx, form := range testPathForms(brainDir) {
			cases = append(cases, posCase{
				name:   "brain_literal_form_" + string(rune('a'+idx)),
				cmd:    `ls "` + strings.TrimRight(form, "/") + `/env/../notes.txt"`,
				expect: "notes.txt",
				exec:   true,
			})
		}
		for idx, form := range testPathForms(mcpDir) {
			cases = append(cases, posCase{
				name:   "mcp_ro_literal_form_" + string(rune('a'+idx)),
				cmd:    `ls "` + strings.TrimRight(form, "/") + `/sub/../schema.json"`,
				expect: "schema.json",
				exec:   true,
			})
		}

		for _, tc := range cases {
			ev := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": tc.cmd, "summary": tc.name}), accessMode, ws, brainDir, projectReadOnly, nil, roRoots, scratchRoots)
			if ev.Verdict != VerdictAllow {
				t.Fatalf("%s [%s]: EvaluateToolCallWithRoots(%q) = %v (%s), want VerdictAllow", label, tc.name, tc.cmd, ev.Verdict, ev.Meta.Reason)
			}
			if !tc.exec {
				continue
			}
			res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": tc.cmd, "summary": tc.name}), nil)
			if err != nil {
				t.Fatalf("%s [%s]: BashTool.Execute(%q) error: %v", label, tc.name, tc.cmd, err)
			}
			body := envBody(t, res)
			if exit := envAttr(res, "exit"); exit != "0" || (tc.expect != "" && !strings.Contains(body, tc.expect)) {
				t.Fatalf("%s [%s]: exit=%q body=%q (want exit 0 containing %q)", label, tc.name, exit, body, tc.expect)
			}
		}
		if prompts.Load() != 0 {
			t.Fatalf("%s: expected 0 unexpected mid-exec prompts, got %d", label, prompts.Load())
		}
	}

	t.Run("positive_auto_child", func(t *testing.T) { runPositive(t, "auto_child", "auto", false, false) })
	t.Run("positive_auto_inproc", func(t *testing.T) { runPositive(t, "auto_inproc", "auto", false, true) })
	t.Run("positive_full_inproc", func(t *testing.T) { runPositive(t, "full_inproc", "full", false, true) })
	t.Run("positive_readonly_inproc", func(t *testing.T) { runPositive(t, "ro_inproc", "auto", true, true) })

	// 2. NEGATIVE: escaping `..`, symlink/junction escapes before `..`, pre-root `..`,
	//    and dynamic inline script `..` MUST ALL STAY STRICTLY DENIED OR GATED!
	sb := NewSandbox(ws)
	sb.AllowExtra(brainDir)
	sb.AllowScratch(scratchDir)
	sb.AllowReadOnlyExtra(mcpDir)
	sb.SetInteractivePolicy("auto", nil)
	sb.SetMidExecApprover(func(ctx context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
		return MidExecApprovalResp{Decision: "deny"}, nil
	}, nil)
	roRoots := sb.ReadOnlyExtraRoots()
	scratchRoots := sb.ScratchRoots()

	// 2a. Escaping symlink/junction before `..`, self-link `..`, re-entering `../scratch/...`,
	//     pre-root `..` through daemon slots, and writes outside scratch MUST be HARD VerdictDeny!
	hardDenyCmds := []string{
		`ls "$SWARM_SCRATCH/evil_junction/../secret.txt"`,
		`ls "$SWARM_SCRATCH"/evil_junction/../secret.txt`,
		`cat "$SWARM_SCRATCH/evil_junction/../secret.txt"`,
		`cd "$SWARM_SCRATCH" && ls evil_junction/../secret.txt`,
		`ls "$SWARM_SCRATCH/self_link/../state.json"`,
		`ls "$SWARM_SCRATCH/../scratch/package.json"`,
		`ls "$BRAIN_DIR/brain_evil_junction/../secret.txt"`,
		`rm "$SWARM_SCRATCH/.."`,
		`rm "$SWARM_SCRATCH/evil_junction/../secret.txt"`,
		`mkdir -p "$SWARM_SCRATCH/../evil_dir"`,
		`echo pwn > "$SWARM_SCRATCH/env/../../pwn.txt"`,
		`echo pwn > "$SWARM_SCRATCH/evil_junction/../secret.txt"`,
		`ls "` + filepath.ToSlash(slotDir) + `/../../swarms/sw_dotdot_test/scratch/package.json"`,
	}
	for _, form := range testPathForms(scratchDir) {
		base := strings.TrimRight(form, "/")
		hardDenyCmds = append(hardDenyCmds,
			`ls "`+base+`/evil_junction/../secret.txt"`,
			`ls "`+base+`/self_link/../state.json"`,
			`ls "`+base+`/../scratch/package.json"`,
		)
	}
	for _, cmd := range hardDenyCmds {
		for _, tc := range []struct {
			mode string
			ro   bool
		}{
			{"auto", false},
			{"full", false},
			{"auto", true},
		} {
			ev := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": cmd, "summary": "Deny escape dotdot"}), tc.mode, ws, brainDir, tc.ro, nil, roRoots, scratchRoots)
			if ev.Verdict != VerdictDeny {
				t.Fatalf("hardDeny mode=%s ro=%v cmd=%q: got %v (%s), want VerdictDeny", tc.mode, tc.ro, cmd, ev.Verdict, ev.Meta.Reason)
			}
		}
	}

	// Direct read/write tools on evil_junction/../secret.txt MUST ALSO be HARD VerdictDeny!
	for _, form := range testPathForms(scratchDir) {
		p := strings.TrimRight(form, "/") + "/evil_junction/../secret.txt"
		for _, mode := range []string{"auto", "full"} {
			if evR := EvaluateToolCallWithRoots("read", mustJSON(t, map[string]any{"path": p}), mode, ws, brainDir, false, nil, roRoots, scratchRoots); evR.Verdict != VerdictDeny {
				t.Fatalf("read tool mode=%s path=%q: got %v (%s), want VerdictDeny", mode, p, evR.Verdict, evR.Meta.Reason)
			}
			if evW := EvaluateToolCallWithRoots("write", mustJSON(t, map[string]any{"path": p, "content": "x"}), mode, ws, brainDir, false, nil, roRoots, scratchRoots); evW.Verdict != VerdictDeny {
				t.Fatalf("write tool mode=%s path=%q: got %v (%s), want VerdictDeny", mode, p, evW.Verdict, evW.Meta.Reason)
			}
		}
	}

	// 2b. Reads escaping out of $SWARM_SCRATCH / $BRAIN_DIR into protected daemon paths
	//     and dynamic inline scripts (`node -e` / `python3 -c`) with `..` MUST be strictly
	//     gated with non-persistable VerdictAsk in auto, full, AND ProjectReadOnly!
	gatedCmds := []string{
		`ls "$SWARM_SCRATCH/.."`,
		`ls "$SWARM_SCRATCH"/..`,
		`ls "$SWARM_SCRATCH/../.."`,
		`ls "$SWARM_SCRATCH"/../..`,
		`ls "$SWARM_SCRATCH/env/../../other"`,
		`ls "$SWARM_SCRATCH/env/../../slots/slot-a/config.json"`,
		`ls "$BRAIN_DIR/.."`,
		`ls "$BRAIN_DIR/../.."`,
		`cd "$SWARM_SCRATCH" && ls ..`,
		`node -e "fs.readFileSync(process.env.SWARM_SCRATCH + '/../state.json')"`,
		`node -e "fs.readFileSync(process.env.SWARM_SCRATCH + '/env/../package.json')"`,
		`node -e "fs.readFileSync(process.env.BRAIN_DIR + '/../state.json')"`,
		`python3 -c "import os; open(os.environ['SWARM_SCRATCH'] + '/../state.json').read()"`,
		`python3 -c "open('` + filepath.ToSlash(scratchDir) + `/env/../package.json').read()"`,
		`node -e "require('fs').readFileSync('` + toTestMSYSPath(scratchDir) + `/env/../package.json','utf8')"`,
	}
	for _, form := range testPathForms(scratchDir) {
		base := strings.TrimRight(form, "/")
		gatedCmds = append(gatedCmds,
			`ls "`+base+`/.."`,
			`ls "`+base+`/../.."`,
			`ls "`+base+`/env/../../other"`,
		)
	}
	for _, cmd := range gatedCmds {
		for _, tc := range []struct {
			mode string
			ro   bool
		}{
			{"auto", false},
			{"full", false},
			{"auto", true},
		} {
			ev := EvaluateToolCallWithRoots("bash", mustJSON(t, map[string]any{"command": cmd, "summary": "Blocked escape or inline dotdot"}), tc.mode, ws, brainDir, tc.ro, nil, roRoots, scratchRoots)
			if ev.Verdict != VerdictAsk || ev.Meta.CanAllowSession || ev.Meta.CanAllowAlways || ev.Meta.ProposedRule != nil {
				t.Fatalf("gated mode=%s ro=%v cmd=%q: got %v meta=%+v, want non-persistable VerdictAsk", tc.mode, tc.ro, cmd, ev.Verdict, ev.Meta)
			}
		}
	}

	// 2c. Real BashTool (`unish`) execution MUST ALSO block escaping `..` reads!
	bt := &BashTool{CWD: ws, Sandbox: sb, LogDir: t.TempDir(), BrainDir: brainDir}
	for _, cmd := range []string{
		`ls "$SWARM_SCRATCH/.."`,
		`ls "$SWARM_SCRATCH/../.."`,
		`ls "$SWARM_SCRATCH/env/../../other"`,
		`cat "$SWARM_SCRATCH/env/../../slots/slot-a/config.json"`,
	} {
		res, err := bt.Execute(context.Background(), mustJSON(t, map[string]any{"command": cmd, "summary": "Real blocked dotdot"}), nil)
		body := envBody(t, res)
		if err == nil && envAttr(res, "exit") == "0" {
			t.Fatalf("REAL BashTool SUCCEEDED on blocked traversal %q! body=%q", cmd, body)
		}
		for _, leak := range []string{"SWARM_STATE_SECRET", "OTHER_SWARM_FILE", "SLOT_DOTDOT_SECRET", "OUTSIDE_DOTDOT_SECRET"} {
			if strings.Contains(body, leak) {
				t.Fatalf("REAL BashTool leaked %q for %q! body=%q", leak, cmd, body)
			}
		}
	}
}
