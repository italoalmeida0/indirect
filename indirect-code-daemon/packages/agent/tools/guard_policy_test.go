package tools

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/italoalmeida0/unish/pkg/unish"
)

func TestSensitiveDaemonReadPolicyAcrossModesAndLayers(t *testing.T) {
	home := t.TempDir()
	ws := filepath.Join(home, "workspace")
	daemonDir := filepath.Join(home, ".indirect-code")
	brainDir := filepath.Join(daemonDir, "brain", "sess1")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(brainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	projectsFile := filepath.Join(daemonDir, "projects.json")
	adminIPCFile := filepath.Join(daemonDir, "admin-ipc.json")
	if err := os.WriteFile(projectsFile, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(adminIPCFile, []byte(`{"token":"secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	readArgs, _ := json.Marshal(map[string]any{"path": projectsFile})
	writeArgs, _ := json.Marshal(map[string]any{"path": projectsFile, "content": "[]"})
	adminReadArgs, _ := json.Marshal(map[string]any{"path": adminIPCFile})
	bashCatArgs, _ := json.Marshal(map[string]any{"command": "cat " + filepath.ToSlash(projectsFile)})
	bashShArgs, _ := json.Marshal(map[string]any{"command": "sh -c 'cat " + filepath.ToSlash(projectsFile) + "'"})
	bashPyArgs, _ := json.Marshal(map[string]any{"command": "python3 -c 'print(open(\"" + filepath.ToSlash(projectsFile) + "\").read())'"})
	bashAdminArgs, _ := json.Marshal(map[string]any{"command": "cat " + filepath.ToSlash(adminIPCFile)})
	imgGlobArgs, _ := json.Marshal(map[string]any{"glob": filepath.ToSlash(daemonDir) + "/*.png"})

	for _, mode := range []string{"ask", "auto", "full"} {
		// 1. Policy = "ask" (default): always VerdictAsk for sensitive daemon reads in all modes.
		askOpts := ToolPolicyOptions{SensitiveDaemonReadPolicy: "ask"}
		for _, tc := range []struct {
			name string
			tool string
			args json.RawMessage
		}{
			{"read", "read", readArgs},
			{"bash-cat", "bash", bashCatArgs},
			{"bash-sh-c", "bash", bashShArgs},
			{"bash-python", "bash", bashPyArgs},
			{"inspect_images-glob", "inspect_images", imgGlobArgs},
		} {
			ev := EvaluateToolCallWithOptions(tc.tool, tc.args, mode, ws, brainDir, false, nil, askOpts)
			if ev.Verdict != VerdictAsk {
				t.Fatalf("mode=%s policy=ask %s: verdict=%s want VerdictAsk (%s)", mode, tc.name, ev.Verdict, ev.Meta.Reason)
			}
			if ev.Meta.GuardKind != GuardKindSensitiveDaemonRead {
				t.Fatalf("mode=%s policy=ask %s: guardKind=%q want %q", mode, tc.name, ev.Meta.GuardKind, GuardKindSensitiveDaemonRead)
			}
		}

		// 2. Policy = "deny": always VerdictDeny for sensitive daemon reads in all modes.
		denyOpts := ToolPolicyOptions{SensitiveDaemonReadPolicy: "deny"}
		for _, tc := range []struct {
			name string
			tool string
			args json.RawMessage
		}{
			{"read", "read", readArgs},
			{"bash-cat", "bash", bashCatArgs},
			{"bash-sh-c", "bash", bashShArgs},
			{"bash-python", "bash", bashPyArgs},
			{"inspect_images-glob", "inspect_images", imgGlobArgs},
		} {
			ev := EvaluateToolCallWithOptions(tc.tool, tc.args, mode, ws, brainDir, false, nil, denyOpts)
			if ev.Verdict != VerdictDeny {
				t.Fatalf("mode=%s policy=deny %s: verdict=%s want VerdictDeny (%s)", mode, tc.name, ev.Verdict, ev.Meta.Reason)
			}
		}

		// 3. Policy = "allow": disables extra sensitive-daemon read guard.
		//    - In "full": allows directly!
		//    - In "ask"/"auto": falls back to normal outside-workspace sandbox (VerdictAsk with CanAllowSession/Always).
		allowOpts := ToolPolicyOptions{SensitiveDaemonReadPolicy: "allow"}
		wantAllowRead := VerdictAsk
		if mode == "full" {
			wantAllowRead = VerdictAllow
		}
		for _, tc := range []struct {
			name string
			tool string
			args json.RawMessage
		}{
			{"read", "read", readArgs},
			{"bash-cat", "bash", bashCatArgs},
			{"bash-sh-c", "bash", bashShArgs},
			{"bash-python", "bash", bashPyArgs},
		} {
			ev := EvaluateToolCallWithOptions(tc.tool, tc.args, mode, ws, brainDir, false, nil, allowOpts)
			if ev.Verdict != wantAllowRead {
				t.Fatalf("mode=%s policy=allow %s: verdict=%s want %s (%s)", mode, tc.name, ev.Verdict, wantAllowRead, ev.Meta.Reason)
			}
			if ev.Meta.GuardKind == GuardKindSensitiveDaemonRead {
				t.Fatalf("mode=%s policy=allow %s must not tag sensitive_daemon_read guard", mode, tc.name)
			}
		}

		// 4. Invariants that NEVER weaken even with policy="allow" in full mode:
		//    a) Writes to sensitive daemon paths are ALWAYS VerdictDeny.
		if ev := EvaluateToolCallWithOptions("write", writeArgs, mode, ws, brainDir, false, nil, allowOpts); ev.Verdict != VerdictDeny {
			t.Fatalf("mode=%s policy=allow write sensitive daemon path: verdict=%s want VerdictDeny", mode, ev.Verdict)
		}
		//    b) admin-ipc.json is ALWAYS VerdictDeny.
		if ev := EvaluateToolCallWithOptions("read", adminReadArgs, mode, ws, brainDir, false, nil, allowOpts); ev.Verdict != VerdictDeny {
			t.Fatalf("mode=%s policy=allow read admin-ipc.json: verdict=%s want VerdictDeny", mode, ev.Verdict)
		}
		if ev := EvaluateToolCallWithOptions("bash", bashAdminArgs, mode, ws, brainDir, false, nil, allowOpts); ev.Verdict != VerdictDeny {
			t.Fatalf("mode=%s policy=allow bash admin-ipc.json: verdict=%s want VerdictDeny", mode, ev.Verdict)
		}
		//    c) Explicit fs_read deny rule ALWAYS wins even with policy="allow".
		denyRules := []PermissionRule{{ID: "r1", Effect: "deny", Kind: "fs_read", Pattern: filepath.ToSlash(daemonDir) + "/**"}}
		if ev := EvaluateToolCallWithOptions("read", readArgs, mode, ws, brainDir, false, denyRules, allowOpts); ev.Verdict != VerdictDeny {
			t.Fatalf("mode=%s policy=allow explicit deny rule: verdict=%s want VerdictDeny", mode, ev.Verdict)
		}
		//    d) Explicit fs_read ask rule still prompts even with policy="allow" in full mode.
		askRules := []PermissionRule{{ID: "r2", Effect: "ask", Kind: "fs_read", Pattern: filepath.ToSlash(daemonDir) + "/**"}}
		if ev := EvaluateToolCallWithOptions("read", readArgs, mode, ws, brainDir, false, askRules, allowOpts); ev.Verdict != VerdictAsk {
			t.Fatalf("mode=%s policy=allow explicit ask rule: verdict=%s want VerdictAsk", mode, ev.Verdict)
		}
	}

	// 5. Runtime Sandbox.CheckReadPath and PolicyRuntime parity in full mode.
	sbAllow := NewSandbox(ws)
	sbAllow.SetInteractivePolicy("full", nil)
	sbAllow.SetGuardPolicies("allow", "ask")
	if err := sbAllow.CheckReadPath(projectsFile); err != nil {
		t.Fatalf("Sandbox.CheckReadPath(full, allow) unexpected err: %v", err)
	}
	if err := sbAllow.CheckReadPath(adminIPCFile); err == nil {
		t.Fatalf("Sandbox.CheckReadPath(full, allow) must still block admin-ipc.json")
	}

	sbDeny := NewSandbox(ws)
	sbDeny.SetInteractivePolicy("full", nil)
	sbDeny.SetGuardPolicies("deny", "ask")
	if err := sbDeny.CheckReadPath(projectsFile); err == nil {
		t.Fatalf("Sandbox.CheckReadPath(full, deny) must block sensitive daemon path")
	}

	// PolicyRuntime parity (full mode + allow vs deny + ask prompt).
	rtAllow, err := NewPolicyRuntime(*sbAllow.BuildRuntimeJail(brainDir), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := rtAllow.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:   unish.OpRead,
		Path: projectsFile,
	}); err != nil {
		t.Fatalf("PolicyRuntime(full, allow) read projects.json unexpected err: %v", err)
	}
	if err := rtAllow.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:   unish.OpWrite,
		Path: projectsFile,
	}); err == nil {
		t.Fatalf("PolicyRuntime(full, allow) must still deny write to sensitive daemon path")
	}
	if err := rtAllow.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:   unish.OpRead,
		Path: adminIPCFile,
	}); err == nil {
		t.Fatalf("PolicyRuntime(full, allow) must still deny admin-ipc.json")
	}

	rtDeny, err := NewPolicyRuntime(*sbDeny.BuildRuntimeJail(brainDir), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := rtDeny.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:   unish.OpRead,
		Path: projectsFile,
	}); err == nil {
		t.Fatalf("PolicyRuntime(full, deny) must deny reading sensitive daemon path")
	}

	sbAsk := NewSandbox(ws)
	sbAsk.SetInteractivePolicy("full", nil)
	sbAsk.SetGuardPolicies("ask", "ask")
	var gotReq MidExecApprovalReq
	rtAsk, err := NewPolicyRuntime(*sbAsk.BuildRuntimeJail(brainDir), nil, func(_ context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
		gotReq = req
		return MidExecApprovalResp{Decision: "once"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rtAsk.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:   unish.OpRead,
		Path: projectsFile,
	}); err != nil {
		t.Fatalf("PolicyRuntime(full, ask) approved read returned err: %v", err)
	}
	if gotReq.GuardKind != GuardKindSensitiveDaemonRead || gotReq.AccessMode != "full" {
		t.Fatalf("PolicyRuntime(full, ask) mid-exec req mismatch: %+v", gotReq)
	}
}

func TestShellPipeToInterpreterPolicyAcrossModes(t *testing.T) {
	ws := t.TempDir()
	brainDir := filepath.Join(t.TempDir(), "brain")

	cmds := []struct {
		name string
		cmd  string
	}{
		{"pipe-bash", "echo 'echo hi' | bash"},
		{"pipe-python", "echo 'print(1)' | python3"},
		{"pipe-node", "echo 'console.log(1)' | node"},
		{"pipe-sudo", "echo pw | sudo -S ls"},
		{"nested-sh-c-pipe-bash", "sh -c 'echo hi | bash'"},
	}

	for _, mode := range []string{"ask", "auto", "full"} {
		for _, tc := range cmds {
			args, _ := json.Marshal(map[string]any{"command": tc.cmd})

			// 1. ask (default): ALWAYS VerdictAsk in all modes (including full AND sh -c!).
			evAsk := EvaluateToolCallWithOptions("bash", args, mode, ws, brainDir, false, nil, ToolPolicyOptions{
				ShellPipeToInterpreterPolicy: "ask",
			})
			if evAsk.Verdict != VerdictAsk {
				t.Fatalf("mode=%s policy=ask %s: verdict=%s want VerdictAsk (%s)", mode, tc.name, evAsk.Verdict, evAsk.Meta.Reason)
			}
			if evAsk.Meta.GuardKind != GuardKindShellPipeToInterpreter {
				t.Fatalf("mode=%s policy=ask %s: guardKind=%q want %q", mode, tc.name, evAsk.Meta.GuardKind, GuardKindShellPipeToInterpreter)
			}

			// 2. deny: ALWAYS VerdictDeny in all modes.
			evDeny := EvaluateToolCallWithOptions("bash", args, mode, ws, brainDir, false, nil, ToolPolicyOptions{
				ShellPipeToInterpreterPolicy: "deny",
			})
			if evDeny.Verdict != VerdictDeny {
				t.Fatalf("mode=%s policy=deny %s: verdict=%s want VerdictDeny (%s)", mode, tc.name, evDeny.Verdict, evDeny.Meta.Reason)
			}

			// 3. allow: in full mode allows directly; in auto/ask falls through to normal shell rules.
			evAllow := EvaluateToolCallWithOptions("bash", args, mode, ws, brainDir, false, nil, ToolPolicyOptions{
				ShellPipeToInterpreterPolicy: "allow",
			})
			if mode == "full" {
				if evAllow.Verdict != VerdictAllow {
					t.Fatalf("mode=full policy=allow %s: verdict=%s want VerdictAllow (%s)", tc.name, evAllow.Verdict, evAllow.Meta.Reason)
				}
			} else {
				if evAllow.Verdict != VerdictAsk {
					t.Fatalf("mode=%s policy=allow %s: verdict=%s want VerdictAsk under normal shell checks", mode, tc.name, evAllow.Verdict)
				}
				if evAllow.Meta.GuardKind == GuardKindShellPipeToInterpreter {
					t.Fatalf("mode=%s policy=allow %s must not trigger shell_pipe_to_interpreter guard", mode, tc.name)
				}
			}
		}
	}

	// 4. Runtime PolicyRuntime OpExec enforcement for nested sh -c pipe in full mode.
	sbDeny := NewSandbox(ws)
	sbDeny.SetInteractivePolicy("full", nil)
	sbDeny.SetGuardPolicies("ask", "deny")
	rtDeny, err := NewPolicyRuntime(*sbDeny.BuildRuntimeJail(brainDir), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := rtDeny.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:      unish.OpExec,
		Binary:  "sh",
		Argv:    []string{"sh", "-c", "echo hi | bash"},
		WorkDir: ws,
	}); err == nil {
		t.Fatalf("PolicyRuntime(full, pipe=deny) must deny sh -c pipe into bash")
	}

	sbAllow := NewSandbox(ws)
	sbAllow.SetInteractivePolicy("full", nil)
	sbAllow.SetGuardPolicies("ask", "allow")
	rtAllow, err := NewPolicyRuntime(*sbAllow.BuildRuntimeJail(brainDir), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := rtAllow.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:      unish.OpExec,
		Binary:  "sh",
		Argv:    []string{"sh", "-c", "echo hi | bash"},
		WorkDir: ws,
	}); err != nil {
		t.Fatalf("PolicyRuntime(full, pipe=allow) unexpected err: %v", err)
	}
}

func TestGuardAuditRegressions(t *testing.T) {
	home := t.TempDir()
	ws := filepath.Join(home, "workspace")
	daemonDir := filepath.Join(home, ".indirect-code")
	brainDir := filepath.Join(daemonDir, "brain", "sess_audit")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(brainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wsFile := filepath.Join(ws, "notes.txt")
	if err := os.WriteFile(wsFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	projectsFile := filepath.Join(daemonDir, "projects.json")
	secretsFile := filepath.Join(daemonDir, "secrets.enc")
	adminIPCFile := filepath.Join(daemonDir, "admin-ipc.json")
	for _, f := range []string{projectsFile, secretsFile, adminIPCFile} {
		if err := os.WriteFile(f, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Advanced shell pipe-to-interpreter forms (env, env -S, subshell, block, versioned python, sh -ce, bash -o pipefail -c, eval).
	advancedPipes := []string{
		"echo hi | env sh",
		"echo hi | env -S 'sh'",
		"echo hi | (bash)",
		"echo hi | { sh; }",
		"echo hi | python3.12",
		"echo hi | xargs env bash",
		"sh -ce 'echo hi | bash'",
		"bash -o pipefail -c 'echo hi | sh'",
		"eval 'echo hi | bash'",
	}
	for _, cmd := range advancedPipes {
		args, _ := json.Marshal(map[string]any{"command": cmd})
		evAsk := EvaluateToolCallWithOptions("bash", args, "full", ws, brainDir, false, nil, ToolPolicyOptions{
			ShellPipeToInterpreterPolicy: "ask",
		})
		if evAsk.Verdict != VerdictAsk || evAsk.Meta.GuardKind != GuardKindShellPipeToInterpreter {
			t.Fatalf("cmd=%q (full, ask): got verdict=%s guard=%q reason=%q; want VerdictAsk + shell_pipe_to_interpreter", cmd, evAsk.Verdict, evAsk.Meta.GuardKind, evAsk.Meta.Reason)
		}
		evDeny := EvaluateToolCallWithOptions("bash", args, "full", ws, brainDir, false, nil, ToolPolicyOptions{
			ShellPipeToInterpreterPolicy: "deny",
		})
		if evDeny.Verdict != VerdictDeny {
			t.Fatalf("cmd=%q (full, deny): got verdict=%s want VerdictDeny", cmd, evDeny.Verdict)
		}
	}

	// 2. PolicyRuntime.ExecShell (run_code $ / child_process.exec) enforces shell_pipe_to_interpreter_policy.
	sbPipeDeny := NewSandbox(ws)
	sbPipeDeny.SetInteractivePolicy("full", nil)
	sbPipeDeny.SetGuardPolicies("ask", "deny")
	rtPipeDeny, err := NewPolicyRuntime(*sbPipeDeny.BuildRuntimeJail(brainDir), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rtPipeDeny.ExecShell(context.Background(), "echo hi | sh", ws, nil, nil, io.Discard, io.Discard); err == nil {
		t.Fatal("PolicyRuntime.ExecShell(full, pipe=deny) must deny piped interpreter")
	}

	sbPipeAsk := NewSandbox(ws)
	sbPipeAsk.SetInteractivePolicy("full", nil)
	sbPipeAsk.SetGuardPolicies("ask", "ask")
	var gotExecShellReq MidExecApprovalReq
	rtPipeAsk, err := NewPolicyRuntime(*sbPipeAsk.BuildRuntimeJail(brainDir), nil, func(_ context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
		gotExecShellReq = req
		return MidExecApprovalResp{Decision: "deny"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rtPipeAsk.ExecShell(context.Background(), "echo hi | sh", ws, nil, nil, io.Discard, io.Discard); err == nil {
		t.Fatal("PolicyRuntime.ExecShell(full, pipe=ask, user deny) must return error")
	}
	if gotExecShellReq.GuardKind != GuardKindShellPipeToInterpreter {
		t.Fatalf("PolicyRuntime.ExecShell(full, pipe=ask) expected guardKind=%q, got %+v", GuardKindShellPipeToInterpreter, gotExecShellReq)
	}

	// 3. env -C updates effectiveCwd for relative sensitive daemon path reads.
	envChdirArgs, _ := json.Marshal(map[string]any{
		"command": "env -C " + filepath.ToSlash(daemonDir) + " cat projects.json",
	})
	evChdir := EvaluateToolCallWithOptions("bash", envChdirArgs, "full", ws, brainDir, false, nil, ToolPolicyOptions{
		SensitiveDaemonReadPolicy: "deny",
	})
	if evChdir.Verdict != VerdictDeny {
		t.Fatalf("env -C daemonDir cat projects.json (full, deny): got %s want VerdictDeny", evChdir.Verdict)
	}

	// 4. Explicit fs_read ask rule still prompts in full mode for shell cat, and BinaryCmd preserves explicitRuleAsk + sensitiveDaemon.
	askRules := []PermissionRule{{ID: "ask-notes", Effect: "ask", Kind: "fs_read", Pattern: "notes.txt"}}
	catNotesArgs, _ := json.Marshal(map[string]any{"command": "cat notes.txt"})
	if ev := EvaluateToolCallWithOptions("bash", catNotesArgs, "full", ws, brainDir, false, askRules, ToolPolicyOptions{}); ev.Verdict != VerdictAsk {
		t.Fatalf("explicit fs_read ask rule in full mode: got %s want VerdictAsk", ev.Verdict)
	}
	compoundArgs, _ := json.Marshal(map[string]any{"command": "echo ok && cat notes.txt"})
	if ev := EvaluateToolCallWithOptions("bash", compoundArgs, "full", ws, brainDir, false, askRules, ToolPolicyOptions{}); ev.Verdict != VerdictAsk {
		t.Fatalf("compound && with explicit fs_read ask rule in full mode: got %s want VerdictAsk", ev.Verdict)
	}

	// 5. Non-early-return VerdictAsk scanning: earlier outside-workspace ask must NOT mask later hard-deny sensitive daemon write.
	outsideFile := filepath.Join(t.TempDir(), "other.txt")
	if err := os.WriteFile(outsideFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	rmArgs, _ := json.Marshal(map[string]any{
		"command": "rm -f " + filepath.ToSlash(outsideFile) + " " + filepath.ToSlash(projectsFile),
	})
	if ev := EvaluateToolCallWithOptions("bash", rmArgs, "auto", ws, brainDir, false, nil, ToolPolicyOptions{SensitiveDaemonReadPolicy: "allow"}); ev.Verdict != VerdictDeny {
		t.Fatalf("rm outside + sensitive daemon file: got %s want VerdictDeny", ev.Verdict)
	}

	// 6. HarnessAssistant hard-blocks secrets.enc.json & admin-ipc.json even with policy="allow" AND via dd if=...
	haOpts := ToolPolicyOptions{SensitiveDaemonReadPolicy: "allow", HarnessAssistant: true}
	secReadArgs, _ := json.Marshal(map[string]any{"path": secretsFile})
	if ev := EvaluateToolCallWithOptions("read", secReadArgs, "full", ws, brainDir, false, nil, haOpts); ev.Verdict != VerdictDeny {
		t.Fatalf("HarnessAssistant read secrets.enc.json with allow: got %s want VerdictDeny", ev.Verdict)
	}
	sbHA := NewSandbox(ws)
	sbHA.SetInteractivePolicy("full", nil)
	sbHA.SetGuardPolicies("allow", "allow")
	sbHA.SetHarnessAssistant(true)
	rtHA, err := NewPolicyRuntime(*sbHA.BuildRuntimeJail(brainDir), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := rtHA.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:      unish.OpExec,
		Binary:  "dd",
		Argv:    []string{"dd", "if=" + secretsFile},
		WorkDir: ws,
	}); err == nil {
		t.Fatal("HarnessAssistant PolicyRuntime OpExec must block dd if=secrets.enc.json")
	}

	// 7. Sandbox.CheckPath, Sandbox.CheckWalkedReadEntry, and Explore cloneReadOnlySandbox parity.
	sbAllow := NewSandbox(ws)
	sbAllow.SetInteractivePolicy("full", nil)
	sbAllow.SetGuardPolicies("allow", "ask")
	if err := sbAllow.CheckPath(projectsFile); err != nil {
		t.Fatalf("Sandbox.CheckPath(full, allow) projects.json unexpected err: %v", err)
	}
	if err := sbAllow.CheckWalkedReadEntry(projectsFile, nil); err != nil {
		t.Fatalf("Sandbox.CheckWalkedReadEntry(full, allow) projects.json unexpected err: %v", err)
	}
	if err := sbAllow.CheckPath(adminIPCFile); err == nil {
		t.Fatal("Sandbox.CheckPath(full, allow) must still block admin-ipc.json")
	}
	clonedAllow := cloneReadOnlySandbox(sbAllow, ws, brainDir)
	if clonedAllow.SensitiveDaemonReadPolicy() != "allow" {
		t.Fatalf("cloneReadOnlySandbox lost SensitiveDaemonReadPolicy: got %q", clonedAllow.SensitiveDaemonReadPolicy())
	}

	sbDeny := NewSandbox(ws)
	sbDeny.SetInteractivePolicy("full", nil)
	sbDeny.SetGuardPolicies("deny", "deny")
	if err := sbDeny.CheckPath(projectsFile); err == nil {
		t.Fatal("Sandbox.CheckPath(full, deny) must block sensitive daemon path")
	}
	if err := sbDeny.CheckWalkedReadEntry(projectsFile, nil); err == nil {
		t.Fatal("Sandbox.CheckWalkedReadEntry(full, deny) must block sensitive daemon path")
	}
	clonedDeny := cloneReadOnlySandbox(sbDeny, ws, brainDir)
	if clonedDeny.SensitiveDaemonReadPolicy() != "deny" || clonedDeny.ShellPipeToInterpreterPolicy() != "deny" {
		t.Fatalf("cloneReadOnlySandbox lost deny guard policies: read=%q pipe=%q", clonedDeny.SensitiveDaemonReadPolicy(), clonedDeny.ShellPipeToInterpreterPolicy())
	}

	// 8. Round-2 audit regressions:
	//    a) Chained env -C, space-separated --chdir/--unset, chained git -C, git --git-dir + --output.
	r2DenyCases := []struct {
		name string
		cmd  string
		opts ToolPolicyOptions
	}{
		{"env-chained-C", "env -C " + filepath.ToSlash(daemonDir) + " -C . cat projects.json", ToolPolicyOptions{SensitiveDaemonReadPolicy: "deny"}},
		{"env-space-chdir", "env --chdir " + filepath.ToSlash(daemonDir) + " cat projects.json", ToolPolicyOptions{SensitiveDaemonReadPolicy: "deny"}},
		{"env-space-unset-pipe", "echo hi | env --unset FOO sh", ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"git-chained-C-output", "git -C " + filepath.ToSlash(daemonDir) + " -C . diff --output=projects.json", ToolPolicyOptions{SensitiveDaemonReadPolicy: "allow"}},
		{"git-dir-output-daemon", "git --git-dir=.git diff --output=" + filepath.ToSlash(projectsFile), ToolPolicyOptions{SensitiveDaemonReadPolicy: "allow"}},
		{"bash-euo-pipefail-c", "bash -euo pipefail -c 'echo hi | sh'", ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"bash-O-extglob-c", "bash -O extglob -c 'echo hi | sh'", ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"bash-rcfile-c", "bash --rcfile /dev/null -c 'echo hi | sh'", ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"bash-co-pipefail", "bash -co pipefail 'echo hi | sh'", ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"eval-dashdash-nested", "eval -- 'eval \"echo hi | sh\"'", ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"pipe-env-S-python", "echo 'print(1)' | env -S 'python3'", ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"pipe-exec-sh", "echo hi | exec sh", ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"pipe-stdbuf-sh", "echo hi | stdbuf -o0 sh", ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"pipe-bun-run-dash", "echo 'console.log(1)' | bun run -", ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"pipe-deno-eval-dash", "echo 'console.log(1)' | deno eval -", ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"ha-python-inline-secrets", "python3 -c 'print(open(\"" + filepath.ToSlash(secretsFile) + "\").read())'", ToolPolicyOptions{SensitiveDaemonReadPolicy: "allow", HarnessAssistant: true}},
		{"ha-python-inline-admin-ipc", "python3 -c 'open(\"admin-ipc.json\")'", ToolPolicyOptions{SensitiveDaemonReadPolicy: "allow", HarnessAssistant: true}},
		{"install-t-daemon", "install -t " + filepath.ToSlash(daemonDir) + " notes.txt", ToolPolicyOptions{SensitiveDaemonReadPolicy: "allow"}},
	}
	for _, tc := range r2DenyCases {
		args, _ := json.Marshal(map[string]any{"command": tc.cmd})
		ev := EvaluateToolCallWithOptions("bash", args, "full", ws, brainDir, false, nil, tc.opts)
		if ev.Verdict != VerdictDeny {
			t.Fatalf("Round-2 case %s (%q): got verdict=%s reason=%q; want VerdictDeny", tc.name, tc.cmd, ev.Verdict, ev.Meta.Reason)
		}
	}

	//    b) PreApprovedScript prevents double-prompting on pre-tool-approved bash, and SnapshotSpec strips it!
	sbPre := NewSandbox(ws)
	sbPre.SetInteractivePolicy("full", nil)
	sbPre.SetGuardPolicies("ask", "ask")
	preSpec := *sbPre.BuildRuntimeJail(brainDir)
	preSpec.PreApprovedScript = "echo ok | sh"
	promptCount := 0
	rtPre, err := NewPolicyRuntime(preSpec, nil, func(_ context.Context, _ MidExecApprovalReq) (MidExecApprovalResp, error) {
		promptCount++
		return MidExecApprovalResp{Decision: "deny"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if snap := rtPre.SnapshotSpec(); snap.PreApprovedScript != "" {
		t.Fatalf("SnapshotSpec must strip PreApprovedScript, got %q", snap.PreApprovedScript)
	}
	// First ExecShell matching PreApprovedScript skips ExecShell re-prompt (promptCount stays 0);
	// second invocation of the same script MUST prompt because PreApprovedScript is one-shot!
	_, _ = rtPre.ExecShell(context.Background(), "echo ok | sh", ws, nil, nil, io.Discard, io.Discard)
	if promptCount != 0 {
		t.Fatalf("PreApprovedScript must skip first ExecShell re-prompt, got promptCount=%d", promptCount)
	}
	_, _ = rtPre.ExecShell(context.Background(), "echo ok | sh", ws, nil, nil, io.Discard, io.Discard)
	if promptCount != 1 {
		t.Fatalf("second ExecShell after one-shot PreApprovedScript must prompt, got promptCount=%d", promptCount)
	}

	// 9. Round-3 audit regressions (P0-1 through P0-5 + P1-1..P1-4):
	//    a) git --output daemon write MUST still be VerdictDeny under DEFAULT policy="ask"!
	gitDefaultAskArgs, _ := json.Marshal(map[string]any{"command": "git diff --output=" + filepath.ToSlash(projectsFile)})
	if ev := EvaluateToolCallWithOptions("bash", gitDefaultAskArgs, "full", ws, brainDir, false, nil, ToolPolicyOptions{SensitiveDaemonReadPolicy: "ask"}); ev.Verdict != VerdictDeny {
		t.Fatalf("git diff --output daemon file (default ask): got %s want VerdictDeny", ev.Verdict)
	}
	//    b) Safe auto commands (awk/sed) in AUTO mode must NOT bypass admin-ipc.json / sensitive daemon checks!
	awkArgs, _ := json.Marshal(map[string]any{"command": `awk 'BEGIN { getline x < "` + filepath.ToSlash(adminIPCFile) + `"; print x }'`})
	if ev := EvaluateToolCallWithOptions("bash", awkArgs, "auto", ws, brainDir, false, nil, ToolPolicyOptions{SensitiveDaemonReadPolicy: "ask"}); ev.Verdict != VerdictDeny {
		t.Fatalf("awk admin-ipc.json in auto mode: got %s want VerdictDeny", ev.Verdict)
	}
	//    c) Clustered env flags (-iS, -iC), trailing `-` (`env -S 'bun run' -`), and options after `-c` (`bash -c --`, `sh -c -e`, `bash -c -o pipefail`).
	r3DenyCases := []struct {
		name string
		cmd  string
		opts ToolPolicyOptions
	}{
		{"env-iS-pipe", "echo hi | env -iS 'FOO=1 sh'", ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"env-iC-daemon", "env -iC " + filepath.ToSlash(daemonDir) + " cat projects.json", ToolPolicyOptions{SensitiveDaemonReadPolicy: "deny"}},
		{"env-S-bun-trailing-dash", "echo 'console.log(1)' | env -S 'bun run' -", ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"pipe-bun-silent-run-dash", "echo 'console.log(1)' | bun --silent run -", ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"bash-c-dashdash", "bash -c -- 'echo hi | sh'", ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"sh-c-dash-e", "sh -c -e 'echo hi | sh'", ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"bash-c-o-pipefail", "bash -c -o pipefail 'cat " + filepath.ToSlash(adminIPCFile) + "'", ToolPolicyOptions{SensitiveDaemonReadPolicy: "ask"}},
	}
	for _, tc := range r3DenyCases {
		args, _ := json.Marshal(map[string]any{"command": tc.cmd})
		ev := EvaluateToolCallWithOptions("bash", args, "full", ws, brainDir, false, nil, tc.opts)
		if ev.Verdict != VerdictDeny {
			t.Fatalf("Round-3 case %s (%q): got verdict=%s reason=%q; want VerdictDeny", tc.name, tc.cmd, ev.Verdict, ev.Meta.Reason)
		}
	}

	//    d) PolicyRuntime.promptUser MUST NOT let broad <ws>/** allow rule bypass protected .env!
	envFile := filepath.Join(ws, ".env")
	if err := os.WriteFile(envFile, []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sbProt := NewSandbox(ws)
	sbProt.SetInteractivePolicy("auto", []PermissionRule{
		{ID: "r_ws_broad", Effect: "allow", Kind: "fs_read", Pattern: filepath.ToSlash(ws) + "/**"},
	})
	if live, ok := sbProt.LiveRules(); !ok || len(live) != 1 {
		t.Fatalf("SetInteractivePolicy must mark Sandbox.LiveRules ok=true, got ok=%v len=%d", ok, len(live))
	}
	protPrompted := false
	rtProt, err := NewPolicyRuntime(*sbProt.BuildRuntimeJail(brainDir), nil, func(_ context.Context, _ MidExecApprovalReq) (MidExecApprovalResp, error) {
		protPrompted = true
		return MidExecApprovalResp{Decision: "deny"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rtProt.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:   unish.OpRead,
		Path: envFile,
	}); err == nil || !protPrompted {
		t.Fatalf("broad <ws>/** allow rule must NOT bypass .env in promptUser: err=%v prompted=%v", err, protPrompted)
	}

	//    e) Explicit net ask rule prompts in PolicyRuntime.CheckAccess even in full mode!
	sbNetAsk := NewSandbox(ws)
	sbNetAsk.SetInteractivePolicy("full", []PermissionRule{
		{ID: "r_net_ask", Effect: "ask", Kind: "net", Pattern: "example.com"},
	})
	netPrompted := false
	rtNetAsk, err := NewPolicyRuntime(*sbNetAsk.BuildRuntimeJail(brainDir), nil, func(_ context.Context, _ MidExecApprovalReq) (MidExecApprovalResp, error) {
		netPrompted = true
		return MidExecApprovalResp{Decision: "deny"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rtNetAsk.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:   unish.OpNetConnect,
		Host: "example.com",
		Port: 443,
	}); err == nil || !netPrompted {
		t.Fatalf("explicit net ask rule must prompt in CheckAccess even in full mode: err=%v prompted=%v", err, netPrompted)
	}

	//    f) Compound command sets BOTH SensitiveDaemonGuard and ShellPipeGuard on primary Meta!
	dualArgs, _ := json.Marshal(map[string]any{"command": "cat " + filepath.ToSlash(projectsFile) + " && echo hi | sh"})
	dualEv := EvaluateToolCallWithOptions("bash", dualArgs, "full", ws, brainDir, false, nil, ToolPolicyOptions{
		SensitiveDaemonReadPolicy:    "ask",
		ShellPipeToInterpreterPolicy: "ask",
	})
	if dualEv.Verdict != VerdictAsk || !dualEv.Meta.SensitiveDaemonGuard || !dualEv.Meta.ShellPipeGuard {
		t.Fatalf("compound dual-guard command must set both guard flags: %+v", dualEv)
	}

	//    g) Round-4 P0-A: awk/sed with an outside or protected file arg MUST NOT short-circuit
	//       on a plain VerdictAsk before checking inline script mentions of admin-ipc.json or
	//       sensitive daemon paths!
	r4OutsideFile := filepath.Join(t.TempDir(), "hosts.txt")
	if err := os.WriteFile(r4OutsideFile, []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	awkBypassArgs, _ := json.Marshal(map[string]any{
		"command": `awk 'BEGIN { getline x < "` + filepath.ToSlash(adminIPCFile) + `"; print x }' ` + filepath.ToSlash(r4OutsideFile),
	})
	if ev := EvaluateToolCallWithOptions("bash", awkBypassArgs, "auto", ws, brainDir, false, nil, ToolPolicyOptions{SensitiveDaemonReadPolicy: "ask"}); ev.Verdict != VerdictDeny {
		t.Fatalf("awk inline admin-ipc.json + outside file arg must hard-deny (not plain VerdictAsk): got %s target=%q", ev.Verdict, ev.Meta.Target)
	}
	awkDenyPolArgs, _ := json.Marshal(map[string]any{
		"command": `awk 'BEGIN { getline x < "` + filepath.ToSlash(projectsFile) + `"; print x }' ` + filepath.ToSlash(envFile),
	})
	if ev := EvaluateToolCallWithOptions("bash", awkDenyPolArgs, "auto", ws, brainDir, false, nil, ToolPolicyOptions{SensitiveDaemonReadPolicy: "deny"}); ev.Verdict != VerdictDeny {
		t.Fatalf("awk inline daemon path + .env arg under deny policy must return VerdictDeny, got %s", ev.Verdict)
	}
	if ev := EvaluateToolCallWithOptions("bash", awkDenyPolArgs, "auto", ws, brainDir, false, nil, ToolPolicyOptions{SensitiveDaemonReadPolicy: "ask"}); ev.Verdict != VerdictAsk || !ev.Meta.SensitiveDaemonGuard {
		t.Fatalf("awk inline daemon path + .env arg under ask policy must upgrade to SensitiveDaemonGuard, got %+v", ev)
	}
	// Earlier generic sensitive mention must NOT mask later hard-blocked admin-ipc.json mention.
	multiMentionArgs, _ := json.Marshal(map[string]any{
		"command": `awk 'BEGIN { print "` + filepath.ToSlash(projectsFile) + `" }' ` + filepath.ToSlash(adminIPCFile),
	})
	if ev := EvaluateToolCallWithOptions("bash", multiMentionArgs, "full", ws, brainDir, false, nil, ToolPolicyOptions{SensitiveDaemonReadPolicy: "allow"}); ev.Verdict != VerdictDeny {
		t.Fatalf("hard-blocked admin-ipc.json must beat earlier generic daemon mention: got %s", ev.Verdict)
	}

	//    h) Round-4 P0-B & P0-C: POSIX `env - COMMAND` and `bash -c - '<script>'`!
	r4DenyCases := []struct {
		name     string
		cmd      string
		access   string
		readOnly bool
		rules    []PermissionRule
		opts     ToolPolicyOptions
	}{
		{"pipe-env-dash-sh", "echo hi | env - sh", "full", false, nil, ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"env-dash-sh-c-pipe", "env - sh -c 'echo hi | sh'", "full", false, nil, ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"env-dash-rm-ro-full", "env - rm keep.txt", "full", true, nil, ToolPolicyOptions{}},
		{"env-dash-rm-ro-auto", "env - rm keep.txt", "auto", true, nil, ToolPolicyOptions{}},
		{"env-dash-exec-deny-rule", "env - rm keep.txt", "full", false, []PermissionRule{{ID: "r_rm_deny", Effect: "deny", Kind: "exec", Pattern: "rm"}}, ToolPolicyOptions{}},
		{"bash-c-single-dash-pipe", "bash -c - 'echo hi | sh'", "full", false, nil, ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"sh-c-single-dash-pipe", "sh -c - 'echo hi | sh'", "full", false, nil, ToolPolicyOptions{ShellPipeToInterpreterPolicy: "deny"}},
		{"bash-c-single-dash-ro", "bash -c - 'rm keep.txt'", "full", true, nil, ToolPolicyOptions{}},
	}
	for _, tc := range r4DenyCases {
		args, _ := json.Marshal(map[string]any{"command": tc.cmd})
		ev := EvaluateToolCallWithOptions("bash", args, tc.access, ws, brainDir, tc.readOnly, tc.rules, tc.opts)
		if ev.Verdict != VerdictDeny {
			t.Fatalf("Round-4 case %s (%q): got verdict=%s reason=%q; want VerdictDeny", tc.name, tc.cmd, ev.Verdict, ev.Meta.Reason)
		}
	}

	//    i) Round-4 P1-A: checkHardBlockedNet blocks foo.localhost on ControlPort & BlockedLoopbackPorts even in full mode!
	sbNetPorts := NewSandbox(ws)
	sbNetPorts.SetInteractivePolicy("full", nil)
	specPorts := *sbNetPorts.BuildRuntimeJail(brainDir)
	specPorts.ControlPort = 54321
	specPorts.BlockedLoopbackPorts = []int{43210}
	rtPorts, err := NewPolicyRuntime(specPorts, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reason := rtPorts.checkHardBlockedNet("foo.localhost", 54321, ""); reason == "" {
		t.Fatalf("checkHardBlockedNet must block foo.localhost:<ControlPort> in full mode")
	}
	if reason := rtPorts.checkHardBlockedNet("foo.localhost", 43210, ""); reason == "" {
		t.Fatalf("checkHardBlockedNet must block foo.localhost:<BlockedLoopbackPort> in full mode")
	}

	//    j) Round-4 P1-B: IP-only `ask` rule must prompt even when hostname matches `allow`!
	sbNetIPAsk := NewSandbox(ws)
	sbNetIPAsk.SetInteractivePolicy("full", []PermissionRule{
		{ID: "r_host_allow", Effect: "allow", Kind: "net", Pattern: "api.example.com:443"},
		{ID: "r_ip_ask", Effect: "ask", Kind: "net", Pattern: "93.184.216.34:443"},
	})
	var ipAskReq MidExecApprovalReq
	ipAskPrompted := false
	rtNetIPAsk, err := NewPolicyRuntime(*sbNetIPAsk.BuildRuntimeJail(brainDir), nil, func(_ context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
		ipAskPrompted = true
		ipAskReq = req
		return MidExecApprovalResp{Decision: "deny"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rtNetIPAsk.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:         unish.OpNetConnect,
		Host:       "api.example.com",
		Port:       443,
		ResolvedIP: "93.184.216.34",
	}); err == nil || !ipAskPrompted || ipAskReq.Target != "93.184.216.34:443" {
		t.Fatalf("IP-only ask rule must prompt with resolved target (not short-circuit via host allow): err=%v prompted=%v target=%q", err, ipAskPrompted, ipAskReq.Target)
	}
}
