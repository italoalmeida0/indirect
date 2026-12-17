package tools

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/italoalmeida0/unish/pkg/unish"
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
