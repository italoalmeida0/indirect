package tools

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

var (
	awkSystemCallRe  = regexp.MustCompile(`\bsystem\s*\(`)
	awkPipeGetlineRe = regexp.MustCompile(`(?:^|[^|])\|&?\s*getline\b`)
	awkPrintPipeRe   = regexp.MustCompile(`\bprintf?\b[^;\n{}]*?(?:^|[^|])\|&?\s*[^\s|]`)
)

// EvaluateShellCommand parses and classifies a shell script using mvdan.cc/sh/v3/syntax
// against ProjectReadOnly, PermissionRules, Protected Workspace Paths, and AccessMode.
func EvaluateShellCommand(
	cmd string,
	cwd string,
	workspace string,
	brainDir string,
	accessMode string,
	projectReadOnly bool,
	rules []PermissionRule,
) PolicyEvaluation {
	return EvaluateShellCommandWithExtraRO(cmd, cwd, workspace, brainDir, accessMode, projectReadOnly, rules, nil)
}

// EvaluateShellCommandWithExtraRO is EvaluateShellCommand with optional
// strictly read-only extra roots (e.g. <daemonRoot>/mcp/ for lazy MCP schemas):
// reads confined inside extraReadOnlyRoots are allowed (unless explicitly
// denied/asked), while writes and escaping symlinks are hard-denied in ALL modes.
func EvaluateShellCommandWithExtraRO(
	cmd string,
	cwd string,
	workspace string,
	brainDir string,
	accessMode string,
	projectReadOnly bool,
	rules []PermissionRule,
	extraReadOnlyRoots []string,
) PolicyEvaluation {
	return EvaluateShellCommandWithRoots(cmd, cwd, workspace, brainDir, accessMode, projectReadOnly, rules, extraReadOnlyRoots, nil)
}

// EvaluateShellCommandWithRoots is EvaluateShellCommand with optional strictly
// read-only extra roots and writable extra scratch roots (e.g. Swarm scratch).
func EvaluateShellCommandWithRoots(
	cmd string,
	cwd string,
	workspace string,
	brainDir string,
	accessMode string,
	projectReadOnly bool,
	rules []PermissionRule,
	extraReadOnlyRoots []string,
	extraScratchRoots []string,
) PolicyEvaluation {
	return EvaluateShellCommandWithOptions(cmd, cwd, workspace, brainDir, accessMode, projectReadOnly, rules, ToolPolicyOptions{
		ExtraReadOnlyRoots: extraReadOnlyRoots,
		ExtraScratchRoots:  extraScratchRoots,
	})
}

// EvaluateShellCommandWithOptions is EvaluateShellCommandWithRoots extended with
// HarnessAssistant / AllowedCLIExe awareness and BlockedLoopbackPorts.
func EvaluateShellCommandWithOptions(
	cmd string,
	cwd string,
	workspace string,
	brainDir string,
	accessMode string,
	projectReadOnly bool,
	rules []PermissionRule,
	opts ToolPolicyOptions,
) PolicyEvaluation {
	extraReadOnlyRoots := opts.ExtraReadOnlyRoots
	extraScratchRoots := opts.ExtraScratchRoots
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		if accessMode == "ask" {
			if eff, _ := MatchRules(rules, "tool", "bash", workspace); eff == "allow" {
				return PolicyEvaluation{Verdict: VerdictAllow}
			}
			return PolicyEvaluation{
				Verdict: VerdictAsk,
				Meta: ToolApprovalMeta{
					Capability: "exec",
					Target:     "bash",
					Reason:     "Ask for approval mode requires confirmation before running shell commands",
					Risk:       "low",
					AccessMode: "ask",
				},
			}
		}
		return PolicyEvaluation{Verdict: VerdictAllow}
	}

	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	prog, err := parser.Parse(strings.NewReader(trimmed), "")
	if err != nil {
		// Unparseable shell syntax: unish uses the exact same parser and will report
		// a syntax error without executing anything. Only prompt in "ask" mode.
		if accessMode == "ask" {
			return PolicyEvaluation{
				Verdict: VerdictAsk,
				Meta: ToolApprovalMeta{
					Capability: "exec",
					Target:     ClipLabel(trimmed),
					Reason:     "Ask for approval mode requires confirmation before running shell commands",
					Risk:       "low",
					AccessMode: "ask",
				},
			}
		}
		return PolicyEvaluation{Verdict: VerdictAllow}
	}

	st := &shellWalkState{
		cwd:                nonEmpty(cwd, workspace),
		workspace:          workspace,
		brainDir:           brainDir,
		accessMode:         accessMode,
		projectReadOnly:    projectReadOnly,
		rules:              rules,
		extraReadOnlyRoots: extraReadOnlyRoots,
		extraScratchRoots:  extraScratchRoots,
		policyOpts:         opts,
	}
	st.initScriptScratchVars(prog)
	st.walkStmts(prog.Stmts)

	if st.deny != nil {
		return *st.deny
	}
	if len(st.asks) > 0 {
		primary := st.asks[0]
		for _, ask := range st.asks {
			if ask.sensitiveDaemon || ask.pipeCodeSink || ask.explicitRuleAsk {
				primary = ask
				break
			}
		}
		// Collect CallGrants from all findings so clicking "Allow once" pre-tool
		// permits every statically inspected sub-operation of this single bash call.
		var combinedGrants []PermissionRule
		hasSensitive := false
		hasPipeCodeSink := false
		hasExplicitRuleAsk := false
		for _, ask := range st.asks {
			combinedGrants = append(combinedGrants, ask.Meta.CallGrants...)
			if ask.sensitiveDaemon || ask.Meta.SensitiveDaemonGuard {
				hasSensitive = true
			}
			if ask.pipeCodeSink || ask.Meta.ShellPipeGuard {
				hasPipeCodeSink = true
			}
			if ask.explicitRuleAsk {
				hasExplicitRuleAsk = true
			}
		}
		// If multiple distinct operations require approval or any is non-persistable,
		// do not offer a misleading single persistent rule.
		if len(st.asks) > 1 {
			primary.Meta.ProposedRule = nil
			primary.Meta.CanAllowSession = false
			primary.Meta.CanAllowAlways = false
			for _, a := range st.asks {
				if riskRank(a.Meta.Risk) > riskRank(primary.Meta.Risk) {
					primary.Meta.Risk = a.Meta.Risk
				}
			}
		}
		primary.sensitiveDaemon = hasSensitive
		primary.pipeCodeSink = hasPipeCodeSink
		primary.explicitRuleAsk = hasExplicitRuleAsk
		primary.Meta.SensitiveDaemonGuard = hasSensitive || primary.Meta.SensitiveDaemonGuard
		primary.Meta.ShellPipeGuard = hasPipeCodeSink || primary.Meta.ShellPipeGuard
		primary.Meta.AccessMode = accessMode
		primary.Meta.CallGrants = combinedGrants
		return primary
	}

	// All AST nodes passed "auto" safety checks!
	// If the session is in "auto" or "full" mode, allow immediately.
	if accessMode == "full" || accessMode == "auto" {
		return PolicyEvaluation{
			Verdict: VerdictAllow,
			Meta:    ToolApprovalMeta{CallGrants: st.callGrants},
		}
	}

	// In "ask" mode: check whether every executed command in the script was
	// ALREADY matched by an explicit "allow" rule (or tool="bash" allow rule).
	if eff, _ := MatchRules(rules, "tool", "bash", workspace); eff == "allow" {
		return PolicyEvaluation{
			Verdict: VerdictAllow,
			Meta:    ToolApprovalMeta{CallGrants: st.callGrants},
		}
	}
	if st.callCount > 0 && st.explicitAllowCount == st.callCount {
		return PolicyEvaluation{
			Verdict: VerdictAllow,
			Meta:    ToolApprovalMeta{CallGrants: st.callGrants},
		}
	}

	// Otherwise in "ask" mode, prompt with low risk and propose a rule when single-command.
	var prop *PermissionRule
	canPersist := false
	if len(st.callArgvs) == 1 {
		prop, canPersist = ProposeExecRule(st.callArgvs[0])
	}
	askCallGrants := append([]PermissionRule(nil), st.callGrants...)
	for _, argv := range st.callArgvs {
		if len(argv) > 0 {
			askCallGrants = append(askCallGrants, PermissionRule{
				Effect:  "allow",
				Kind:    "exec",
				Pattern: strings.Join(argv, " "),
			})
		}
	}
	return PolicyEvaluation{
		Verdict: VerdictAsk,
		Meta: ToolApprovalMeta{
			Capability:      "exec",
			Target:          ClipLabel(trimmed),
			Reason:          "Ask for approval mode requires confirmation before running shell commands",
			Risk:            "low",
			AccessMode:      "ask",
			ProposedRule:    prop,
			CanAllowSession: canPersist,
			CanAllowAlways:  canPersist,
			CallGrants:      askCallGrants,
		},
	}
}

func riskRank(r string) int {
	switch r {
	case "high":
		return 3
	case "medium":
		return 2
	default:
		return 1
	}
}

type sensitiveVarInfo struct {
	target         string
	readDeny       bool
	readDenyReason string
	readAsk        bool
}

func isHardBlockedDaemonMention(target string) bool {
	if IsHardBlockedDaemonSecretPath(target) {
		return true
	}
	lower := strings.ToLower(strings.ReplaceAll(target, "\\", "/"))
	for _, marker := range []string{
		"admin-ipc.json",
		"secrets.enc",
		"secrets.json",
		"secrets_transport.key",
		"mcp_secrets.json",
		"mcp_oauth_tokens.json",
		"/mcp_pids/",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	if strings.Contains(lower, "config.json") {
		if strings.Contains(lower, ".indirect-code") || strings.Contains(lower, "indirect_data_dir") || strings.Contains(lower, "/slots/") {
			return true
		}
		for _, r := range ProtectedDaemonRoots() {
			rn := strings.ToLower(strings.TrimRight(filepath.ToSlash(filepath.Clean(r)), "/"))
			if len(rn) >= 4 && strings.Contains(lower, rn) {
				return true
			}
		}
	}
	return false
}

func sensitiveDaemonReadEval(opts ToolPolicyOptions, target, askReason, denyReason, accessMode, rawCmdStr string) (PolicyEvaluation, bool) {
	if isAdminIPCFilePath(target) || strings.Contains(strings.ToLower(target), "admin-ipc.json") {
		return PolicyEvaluation{
			Verdict:         VerdictDeny,
			sensitiveDaemon: true,
			Meta: ToolApprovalMeta{
				Capability:           "fs_read",
				Target:               target,
				Reason:               fmt.Sprintf("Protected daemon admin IPC path: accessing %q is not allowed", target),
				SensitiveDaemonGuard: true,
			},
		}, true
	}
	if opts.HarnessAssistant && isHardBlockedDaemonMention(target) {
		return PolicyEvaluation{
			Verdict:         VerdictDeny,
			sensitiveDaemon: true,
			Meta: ToolApprovalMeta{
				Capability:           "fs_read",
				Target:               target,
				Reason:               fmt.Sprintf("Protected daemon secret path: accessing %q is not allowed", target),
				SensitiveDaemonGuard: true,
			},
		}, true
	}
	switch NormalizeGuardPolicy(opts.SensitiveDaemonReadPolicy) {
	case "allow":
		return PolicyEvaluation{}, false
	case "deny":
		return PolicyEvaluation{
			Verdict:         VerdictDeny,
			sensitiveDaemon: true,
			Meta: ToolApprovalMeta{
				Capability:           "fs_read",
				Target:               target,
				Reason:               nonEmpty(denyReason, fmt.Sprintf("Reading protected daemon path %q is denied by host security settings", target)),
				GuardKind:            GuardKindSensitiveDaemonRead,
				SensitiveDaemonGuard: true,
			},
		}, true
	default:
		ev := askNonPersistable("fs_read", target, askReason, "high", accessMode, rawCmdStr)
		ev.sensitiveDaemon = true
		ev.Meta.GuardKind = GuardKindSensitiveDaemonRead
		ev.Meta.SensitiveDaemonGuard = true
		return ev, true
	}
}

type shellWalkState struct {
	cwd                 string
	workspace           string
	brainDir            string
	accessMode          string
	projectReadOnly     bool
	rules               []PermissionRule
	extraReadOnlyRoots  []string
	extraScratchRoots   []string
	policyOpts          ToolPolicyOptions
	taintedIndirectBin  bool
	trustedVars         map[string]string
	sensitiveVarTargets map[string]sensitiveVarInfo
	deny                *PolicyEvaluation
	asks                []PolicyEvaluation
	callGrants          []PermissionRule
	callArgvs           [][]string
	callCount           int
	explicitAllowCount  int
}

func (s *shellWalkState) initScriptScratchVars(prog *syntax.File) {
	initial := make(map[string]string, 3)
	if v := formatScratchEnvPath(s.brainDir); v != "" {
		initial["BRAIN_DIR"] = v
	}
	for _, sr := range s.extraScratchRoots {
		if v := formatScratchEnvPath(sr); v != "" {
			initial["SWARM_SCRATCH"] = v
			break
		}
	}
	if s.policyOpts.HarnessAssistant && strings.TrimSpace(s.policyOpts.AllowedCLIExe) != "" {
		initial["INDIRECT_BIN"] = strings.TrimSpace(s.policyOpts.AllowedCLIExe)
	}

	tainted := make(map[string]bool, 3)
	taintBoth := func() {
		tainted["BRAIN_DIR"] = true
		tainted["SWARM_SCRATCH"] = true
		tainted["INDIRECT_BIN"] = true
	}
	taintName := func(name string) {
		if name == "BRAIN_DIR" || name == "SWARM_SCRATCH" || name == "INDIRECT_BIN" {
			tainted[name] = true
		}
	}

	sensitiveVars := make(map[string]sensitiveVarInfo)
	checkAssignSensitive := func(name string, w *syntax.Word) {
		if name == "" || w == nil {
			return
		}
		lit, ok := wordStaticStringWithVars(w, initial)
		if !ok || strings.TrimSpace(lit) == "" {
			return
		}
		resolved := resolvePathForPolicy(s.cwd, expandHomePrefix(lit))
		writeEv := EvaluateFSCheckWithOptions("fs_write", "", resolved, lit, "full", s.workspace, s.brainDir, false, nil, s.policyOpts)
		if writeEv.Verdict == VerdictDeny {
			readEv := EvaluateFSCheckWithOptions("fs_read", "", resolved, lit, "full", s.workspace, s.brainDir, false, nil, s.policyOpts)
			info := sensitiveVarInfo{
				target:         resolved,
				readDeny:       readEv.Verdict == VerdictDeny,
				readDenyReason: readEv.Meta.Reason,
				readAsk:        readEv.Verdict == VerdictAsk,
			}
			if prev, exists := sensitiveVars[name]; exists {
				// Fail-closed merge if assigned multiple times.
				if !info.readDeny && prev.readDeny {
					info.readDenyReason = prev.readDenyReason
				}
				info.readDeny = info.readDeny || prev.readDeny
				info.readAsk = info.readAsk || prev.readAsk
			}
			sensitiveVars[name] = info
		}
	}

	if prog != nil {
		syntax.Walk(prog, func(n syntax.Node) bool {
			switch x := n.(type) {
			case *syntax.DeclClause:
				variant := ""
				if x.Variant != nil {
					variant = x.Variant.Value
				}
				if variant == "nameref" {
					taintBoth()
				}
				for _, as := range x.Args {
					if as.Naked && as.Name == nil {
						if as.Value != nil {
							lit, ok := wordStaticString(as.Value)
							if !ok || lit == "-n" || (strings.HasPrefix(lit, "-") && !strings.HasPrefix(lit, "--") && strings.ContainsRune(lit[1:], 'n')) {
								taintBoth()
							}
						} else {
							taintBoth()
						}
						continue
					}
					if as.Name != nil {
						if !(variant == "export" && as.Naked && as.Value == nil && as.Array == nil) {
							taintName(as.Name.Value)
						}
						if as.Value != nil {
							checkAssignSensitive(as.Name.Value, as.Value)
						}
					}
				}

			case *syntax.CallExpr:
				for _, as := range x.Assigns {
					if as.Name != nil {
						taintName(as.Name.Value)
						if as.Value != nil {
							checkAssignSensitive(as.Name.Value, as.Value)
						}
					}
				}
				if len(x.Args) == 0 {
					return true
				}
				rawArgv, rawDyn := wordsToArgv(x.Args)
				if len(rawArgv) == 0 {
					return true
				}
				if rawDyn[0] {
					if !(s.policyOpts.HarnessAssistant && isPlainParamWord(x.Args[0], "INDIRECT_BIN")) {
						taintBoth()
					}
					return true
				}
				// Unwrap env / command / builtin to inspect variable-mutating commands.
				idx := 0
				for idx < len(rawArgv) {
					if rawDyn[idx] {
						taintBoth()
						return true
					}
					b := baseProgName(rawArgv[idx])
					switch b {
					case "builtin", "command":
						idx++
						for idx < len(rawArgv) && !rawDyn[idx] && strings.HasPrefix(rawArgv[idx], "-") {
							if rawArgv[idx] == "--" {
								idx++
								break
							}
							idx++
						}
						continue
					case "env":
						idx++
						for idx < len(rawArgv) {
							if rawDyn[idx] {
								taintBoth()
								break
							}
							a := rawArgv[idx]
							if a == "--" {
								idx++
								break
							}
							if a == "-i" || a == "--ignore-environment" || a == "-S" || a == "--split-string" || strings.HasPrefix(a, "-S") || strings.HasPrefix(a, "--split-string=") {
								taintBoth()
								idx++
								continue
							}
							if a == "-u" || a == "--unset" {
								if idx+1 < len(rawArgv) {
									if rawDyn[idx+1] {
										taintBoth()
									} else {
										taintName(rawArgv[idx+1])
									}
									idx += 2
								} else {
									idx++
								}
								continue
							}
							if strings.HasPrefix(a, "--unset=") {
								taintName(strings.TrimPrefix(a, "--unset="))
								idx++
								continue
							}
							if strings.HasPrefix(a, "-") {
								if a == "-C" && idx+1 < len(rawArgv) {
									idx += 2
								} else {
									idx++
								}
								continue
							}
							if isEnvAssignToken(a) {
								if eq := strings.IndexByte(a, '='); eq > 0 {
									taintName(a[:eq])
								}
								idx++
								continue
							}
							break
						}
						continue
					}
					break
				}
				if idx >= len(rawArgv) {
					return true
				}
				bin := baseProgName(rawArgv[idx])
				switch bin {
				case "eval", "source", ".":
					taintBoth()
				case "unset", "read", "mapfile", "readarray", "getopts":
					for i := idx + 1; i < len(rawArgv); i++ {
						if rawDyn[i] {
							taintBoth()
							break
						}
						taintName(rawArgv[i])
					}
				case "printf":
					for i := idx + 1; i < len(rawArgv); i++ {
						if rawDyn[i] {
							taintBoth()
							break
						}
						a := rawArgv[i]
						if a == "--" {
							break
						}
						if a == "-v" && i+1 < len(rawArgv) {
							if rawDyn[i+1] {
								taintBoth()
							} else {
								taintName(rawArgv[i+1])
							}
							i++
							continue
						}
						if strings.HasPrefix(a, "-v") && len(a) > 2 {
							taintName(a[2:])
						}
					}
				}

			case *syntax.WordIter:
				if x.Name != nil {
					taintName(x.Name.Value)
				}

			case *syntax.ParamExp:
				if x.Param != nil && x.Exp != nil {
					switch x.Exp.Op {
					case syntax.AssignUnset, syntax.AssignUnsetOrNull:
						taintName(x.Param.Value)
					}
				}

			case *syntax.ArithmCmd, *syntax.ArithmExp:
				syntax.Walk(x, func(an syntax.Node) bool {
					if lit, ok := an.(*syntax.Lit); ok {
						taintName(lit.Value)
					}
					return true
				})
			}
			return true
		})
	}

	s.taintedIndirectBin = tainted["INDIRECT_BIN"]
	if len(initial) > 0 {
		trusted := make(map[string]string, len(initial))
		for k, v := range initial {
			if !tainted[k] && v != "" {
				trusted[k] = v
			}
		}
		if len(trusted) > 0 {
			s.trustedVars = trusted
		}
	}
	if len(sensitiveVars) > 0 {
		s.sensitiveVarTargets = sensitiveVars
	}
}

func (s *shellWalkState) wordSensitiveVarTarget(w *syntax.Word) (sensitiveVarInfo, bool) {
	if w == nil || len(s.sensitiveVarTargets) == 0 {
		return sensitiveVarInfo{}, false
	}
	var found sensitiveVarInfo
	okFound := false
	syntax.Walk(w, func(n syntax.Node) bool {
		if okFound {
			return false
		}
		if pe, ok := n.(*syntax.ParamExp); ok && pe.Param != nil {
			if info, exists := s.sensitiveVarTargets[pe.Param.Value]; exists {
				found = info
				okFound = true
				return false
			}
		}
		return true
	})
	return found, okFound
}

func (s *shellWalkState) checkSensitiveVarCall(words []*syntax.Word, argv []string, dynamic []bool) {
	if len(s.sensitiveVarTargets) == 0 || len(argv) == 0 {
		return
	}
	innerArgv, _, _, _ := unwrapArgvWithDynamic(argv, dynamic)
	if len(innerArgv) == 0 {
		return
	}
	bin := baseProgName(innerArgv[0])
	switch bin {
	case "echo", "printf", "export", "unset", "local", "declare", "typeset", "readonly", "true", "false", ":":
		return
	}
	writes := commandWritesPaths(bin, innerArgv[1:])
	switch bin {
	case "rm", "rmdir", "del", "shred", "mkdir", "touch", "mv", "cp", "ln", "truncate", "install", "patch", "tee", "tar", "unzip", "chmod", "chown", "chgrp", "dd", "rsync":
		writes = true
	}
	for _, w := range words {
		info, ok := s.wordSensitiveVarTarget(w)
		if !ok {
			continue
		}
		if writes || info.readDeny {
			capKind := "fs_write"
			reason := fmt.Sprintf("Protected daemon path: modifying %q is not allowed", info.target)
			if !writes && info.readDeny {
				capKind = "fs_read"
				reason = nonEmpty(info.readDenyReason, fmt.Sprintf("Path %q escapes allowed root via symlink", info.target))
			}
			s.recordEval(PolicyEvaluation{
				Verdict: VerdictDeny,
				Meta: ToolApprovalMeta{
					Capability: capKind,
					Target:     info.target,
					Reason:     reason,
				},
			}, false)
			return
		}
		if info.readAsk {
			rawCmdStr := normalizeExecString(strings.Join(innerArgv, " "))
			if ev, block := sensitiveDaemonReadEval(
				s.policyOpts,
				info.target,
				fmt.Sprintf("Reading protected daemon path %q requires explicit one-time confirmation", info.target),
				"",
				s.accessMode,
				rawCmdStr,
			); block {
				s.recordEval(ev, false)
				return
			}
		}
	}
}

func (s *shellWalkState) recordEval(ev PolicyEvaluation, explicitAllow bool) {
	if s.deny != nil {
		return
	}
	switch ev.Verdict {
	case VerdictDeny:
		cp := ev
		s.deny = &cp
	case VerdictAsk:
		s.asks = append(s.asks, ev)
	case VerdictAllow:
		s.callGrants = append(s.callGrants, ev.Meta.CallGrants...)
		if explicitAllow {
			s.explicitAllowCount++
		}
	}
}

func (s *shellWalkState) walkStmts(stmts []*syntax.Stmt) {
	for _, st := range stmts {
		if s.deny != nil {
			return
		}
		s.walkStmt(st)
	}
}

func (s *shellWalkState) walkStmt(st *syntax.Stmt) {
	if st == nil || s.deny != nil {
		return
	}
	for _, redir := range st.Redirs {
		s.checkRedirect(redir)
		if s.deny != nil {
			return
		}
	}
	if st.Cmd != nil {
		s.walkCommand(st.Cmd)
	}
}

func (s *shellWalkState) walkCommand(cmd syntax.Command) {
	if cmd == nil || s.deny != nil {
		return
	}
	switch c := cmd.(type) {
	case *syntax.CallExpr:
		// Inspect any embedded command/process substitutions inside words and assignments first,
		// and flag dangerous execution environment variable assignments.
		for _, as := range c.Assigns {
			if as.Value != nil {
				s.walkWordSubscripts(as.Value)
			}
			if as.Array != nil {
				for _, elem := range as.Array.Elems {
					if elem.Value != nil {
						s.walkWordSubscripts(elem.Value)
					}
				}
			}
			s.checkScratchVarSpoofAssign(as)
			if as.Name != nil && isDangerousExecEnvVar(as.Name.Value) && s.accessMode != "full" {
				s.recordEval(askNonPersistable(
					"exec",
					ClipLabel(formatSyntaxNode(c)),
					fmt.Sprintf("Setting dangerous execution environment variable %q requires approval", as.Name.Value),
					"high",
					s.accessMode,
					"",
				), false)
			}
		}
		for _, w := range c.Args {
			s.walkWordSubscripts(w)
		}
		if s.deny != nil {
			return
		}
		if len(c.Args) == 0 {
			return // pure variable assignment
		}
		argv, dynamic := s.wordsToArgv(c.Args)
		s.checkSensitiveVarCall(c.Args, argv, dynamic)
		if s.deny != nil {
			return
		}
		s.evalCall(argv, dynamic)

	case *syntax.BinaryCmd:
		if c.Op == syntax.Pipe || c.Op == syntax.PipeAll {
			if sinkBin := pipelineCodeSink(c.Y); sinkBin != "" {
				full := formatSyntaxNode(c)
				switch NormalizeGuardPolicy(s.policyOpts.ShellPipeToInterpreterPolicy) {
				case "deny":
					s.recordEval(PolicyEvaluation{
						Verdict:      VerdictDeny,
						pipeCodeSink: true,
						Meta: ToolApprovalMeta{
							Capability: "exec",
							Target:     ClipLabel(full),
							Reason:     fmt.Sprintf("Piping output directly into %s is denied by host security settings", sinkBin),
							Risk:       "high",
							AccessMode: s.accessMode,
							GuardKind:  GuardKindShellPipeToInterpreter,
						},
					}, false)
					return
				case "allow":
					// Extra pipe-to-interpreter guard disabled by host setting;
					// fall through to inspect LHS and RHS normally under the active mode.
				default:
					s.recordEval(PolicyEvaluation{
						Verdict:      VerdictAsk,
						pipeCodeSink: true,
						Meta: ToolApprovalMeta{
							Capability:      "exec",
							Target:          ClipLabel(full),
							Reason:          fmt.Sprintf("Piping output directly into %s executes dynamic code and requires approval", sinkBin),
							Risk:            "high",
							AccessMode:      s.accessMode,
							GuardKind:       GuardKindShellPipeToInterpreter,
							ShellPipeGuard:  true,
							ProposedRule:    nil,
							CanAllowSession: false,
							CanAllowAlways:  false,
						},
					}, false)
					// Still check LHS/RHS for hard denies (e.g. ProjectReadOnly or
					// sensitiveDaemonReadPolicy=deny), while merging CallGrants and
					// sensitiveDaemon/explicitRuleAsk flags from suppressed child asks.
					savedAsks := len(s.asks)
					savedCwd := s.cwd
					s.walkStmt(c.X)
					s.cwd = savedCwd
					s.walkStmt(c.Y)
					s.cwd = savedCwd
					if len(s.asks) > savedAsks && savedAsks > 0 {
						base := &s.asks[savedAsks-1]
						for _, extra := range s.asks[savedAsks:] {
							base.Meta.CallGrants = append(base.Meta.CallGrants, extra.Meta.CallGrants...)
							if extra.sensitiveDaemon || extra.Meta.SensitiveDaemonGuard {
								base.sensitiveDaemon = true
								base.Meta.SensitiveDaemonGuard = true
							}
							if extra.pipeCodeSink || extra.Meta.ShellPipeGuard {
								base.pipeCodeSink = true
								base.Meta.ShellPipeGuard = true
							}
							if extra.explicitRuleAsk {
								base.explicitRuleAsk = true
							}
						}
						s.asks = s.asks[:savedAsks]
					}
					return
				}
			}
			savedCwd := s.cwd
			s.walkStmt(c.X)
			s.cwd = savedCwd
			s.walkStmt(c.Y)
			s.cwd = savedCwd
			return
		}
		// Sequential && or ||
		s.walkStmt(c.X)
		s.walkStmt(c.Y)

	case *syntax.Subshell:
		savedCwd := s.cwd
		s.walkStmts(c.Stmts)
		s.cwd = savedCwd

	case *syntax.Block:
		s.walkStmts(c.Stmts)

	case *syntax.IfClause:
		for cur := c; cur != nil; cur = cur.Else {
			s.walkStmts(cur.Cond)
			saved := s.cwd
			s.walkStmts(cur.Then)
			s.cwd = saved
		}

	case *syntax.WhileClause:
		s.walkStmts(c.Cond)
		saved := s.cwd
		s.walkStmts(c.Do)
		s.cwd = saved

	case *syntax.ForClause:
		if wi, ok := c.Loop.(*syntax.WordIter); ok {
			for _, w := range wi.Items {
				s.walkWordSubscripts(w)
			}
		}
		saved := s.cwd
		s.walkStmts(c.Do)
		s.cwd = saved

	case *syntax.CaseClause:
		if c.Word != nil {
			s.walkWordSubscripts(c.Word)
		}
		for _, it := range c.Items {
			saved := s.cwd
			s.walkStmts(it.Stmts)
			s.cwd = saved
		}

	case *syntax.DeclClause:
		for _, as := range c.Args {
			if as.Value != nil {
				s.walkWordSubscripts(as.Value)
			}
			s.checkScratchVarSpoofAssign(as)
			if as.Name != nil && isDangerousExecEnvVar(as.Name.Value) && s.accessMode != "full" {
				s.recordEval(askNonPersistable(
					"exec",
					ClipLabel(formatSyntaxNode(c)),
					fmt.Sprintf("Exporting dangerous execution environment variable %q requires approval", as.Name.Value),
					"high",
					s.accessMode,
					"",
				), false)
			}
		}

	case *syntax.FuncDecl:
		saved := s.cwd
		s.walkStmt(c.Body)
		s.cwd = saved

	case *syntax.CoprocClause:
		saved := s.cwd
		s.walkStmt(c.Stmt)
		s.cwd = saved

	case *syntax.TimeClause:
		s.walkStmt(c.Stmt)
	}
}

func (s *shellWalkState) walkWordSubscripts(w *syntax.Word) {
	if w == nil || s.deny != nil {
		return
	}
	syntax.Walk(w, func(n syntax.Node) bool {
		if s.deny != nil {
			return false
		}
		switch sub := n.(type) {
		case *syntax.CmdSubst:
			saved := s.cwd
			s.walkStmts(sub.Stmts)
			s.cwd = saved
			return false
		case *syntax.ProcSubst:
			saved := s.cwd
			s.walkStmts(sub.Stmts)
			s.cwd = saved
			return false
		}
		return true
	})
}

func isScriptPipeInterpreter(bin string) bool {
	switch bin {
	case "python", "python2", "python3", "pypy", "pypy3",
		"node", "nodejs", "bun", "deno",
		"perl", "ruby", "php", "lua", "luajit", "osascript":
		return true
	}
	for _, prefix := range []string{"python2.", "python3.", "pypy2.", "pypy3.", "perl5.", "ruby2.", "ruby3.", "php7.", "php8.", "lua5."} {
		if strings.HasPrefix(bin, prefix) {
			return true
		}
	}
	return false
}

func scriptInterpreterFlagTakesValue(bin, flag string) bool {
	if strings.Contains(flag, "=") {
		return false
	}
	switch flag {
	case "-W", "-X", "-Q", "-m", "-c", "-e", "-E", "-r", "-I", "-L", "-M", "-d",
		"--require", "--import", "--loader", "--experimental-loader", "--env-file",
		"--env-file-if-exists", "--conditions", "--eval", "--print", "--check",
		"--config", "--import-map", "--preload":
		return true
	}
	if strings.HasPrefix(bin, "node") && flag == "-p" {
		return true
	}
	return false
}

func scriptInterpreterExecutesStdin(bin string, args []string) bool {
	if bin == "bun" || bin == "deno" {
		for idx := 0; idx < len(args); idx++ {
			a := args[idx]
			if a == "--" {
				break
			}
			if a == "-" {
				return true
			}
			if strings.HasPrefix(a, "-") {
				if scriptInterpreterFlagTakesValue(bin, a) {
					idx++
				}
				continue
			}
			sub := strings.ToLower(a)
			if (bin == "bun" && sub == "run") || (bin == "deno" && (sub == "run" || sub == "eval")) {
				for _, rest := range args[idx+1:] {
					if rest == "-" {
						return true
					}
				}
			}
			break
		}
	}
	hasFileArg := false
	hasInlineCodeFlag := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) {
				if args[i+1] == "-" {
					return true
				}
				hasFileArg = true
			}
			break
		}
		if a == "-" {
			return true
		}
		if strings.HasPrefix(a, "-") {
			switch a {
			case "-c", "-m", "-e", "--eval", "-p", "--print":
				hasInlineCodeFlag = true
				i++
				continue
			}
			if scriptInterpreterFlagTakesValue(bin, a) {
				i++
			}
			continue
		}
		hasFileArg = true
		break
	}
	return !hasFileArg && !hasInlineCodeFlag
}

func pipelineCodeSinkStmts(stmts []*syntax.Stmt) string {
	for _, st := range stmts {
		if b := pipelineCodeSink(st); b != "" {
			return b
		}
	}
	return ""
}

func unwrapPipeSinkArgv(argv []string) []string {
	unwrapped, _ := unwrapExecArgv(argv)
	unwrapped, _, _, envInfo := unwrapArgvWithDynamic(unwrapped, nil)
	if envInfo.hasSplitString && envInfo.splitValue != "" {
		if splitFields := strings.Fields(envInfo.splitValue); len(splitFields) > 0 {
			if len(unwrapped) > 0 && baseProgName(unwrapped[0]) == "env" {
				// Bare `env -S 'python3'` left the original `env` argv intact;
				// replace it with splitFields instead of prepending onto `env`.
				unwrapped = splitFields
			} else {
				unwrapped = append(splitFields, unwrapped...)
			}
			unwrapped, _, _, _ = unwrapArgvWithDynamic(unwrapped, nil)
		}
	}
	return unwrapped
}

func pipelineCodeSink(st *syntax.Stmt) string {
	if st == nil || st.Cmd == nil {
		return ""
	}
	switch c := st.Cmd.(type) {
	case *syntax.CallExpr:
		argv, _ := wordsToArgv(c.Args)
		unwrapped := unwrapPipeSinkArgv(argv)
		if len(unwrapped) == 0 {
			return ""
		}
		bin := baseProgName(unwrapped[0])
		if bin == "xargs" {
			sub := unwrapPipeSinkArgv(extractXargsSubcommand(unwrapped[1:]))
			if len(sub) == 0 {
				return ""
			}
			unwrapped = sub
			bin = baseProgName(unwrapped[0])
		}
		if isShellInterpreterBinary(bin) {
			return bin
		}
		if isScriptPipeInterpreter(bin) && scriptInterpreterExecutesStdin(bin, unwrapped[1:]) {
			return bin
		}
		switch bin {
		case "sudo", "su", "doas", "pkexec", "runas":
			return bin
		}
	case *syntax.BinaryCmd:
		if b := pipelineCodeSink(c.X); b != "" {
			return b
		}
		return pipelineCodeSink(c.Y)
	case *syntax.Subshell:
		return pipelineCodeSinkStmts(c.Stmts)
	case *syntax.Block:
		return pipelineCodeSinkStmts(c.Stmts)
	case *syntax.TimeClause:
		return pipelineCodeSink(c.Stmt)
	case *syntax.CoprocClause:
		return pipelineCodeSink(c.Stmt)
	case *syntax.IfClause:
		for cur := c; cur != nil; cur = cur.Else {
			if b := pipelineCodeSinkStmts(cur.Cond); b != "" {
				return b
			}
			if b := pipelineCodeSinkStmts(cur.Then); b != "" {
				return b
			}
		}
	case *syntax.WhileClause:
		if b := pipelineCodeSinkStmts(c.Cond); b != "" {
			return b
		}
		return pipelineCodeSinkStmts(c.Do)
	case *syntax.ForClause:
		return pipelineCodeSinkStmts(c.Do)
	case *syntax.CaseClause:
		for _, item := range c.Items {
			if b := pipelineCodeSinkStmts(item.Stmts); b != "" {
				return b
			}
		}
	}
	return ""
}

func formatSyntaxNode(n syntax.Node) string {
	var sb strings.Builder
	if err := syntax.NewPrinter().Print(&sb, n); err == nil {
		return strings.TrimSpace(sb.String())
	}
	return ""
}

func (s *shellWalkState) checkRedirect(r *syntax.Redirect) {
	if r == nil || r.Word == nil {
		return
	}
	s.walkWordSubscripts(r.Word)
	if s.deny != nil {
		return
	}
	switch r.Op {
	case syntax.DplIn, syntax.DplOut, syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc:
		return // fd dup (2>&1) or heredoc
	}
	lit, isStatic := s.wordStaticString(r.Word)
	if !isStatic || lit == "" {
		if info, ok := s.wordSensitiveVarTarget(r.Word); ok {
			if r.Op == syntax.RdrIn {
				if info.readDeny {
					s.recordEval(PolicyEvaluation{
						Verdict: VerdictDeny,
						Meta: ToolApprovalMeta{
							Capability: "fs_read",
							Target:     info.target,
							Reason:     nonEmpty(info.readDenyReason, fmt.Sprintf("Path %q escapes allowed root via symlink", info.target)),
						},
					}, false)
				} else if info.readAsk {
					if ev, block := sensitiveDaemonReadEval(
						s.policyOpts,
						info.target,
						fmt.Sprintf("Reading protected daemon path %q requires explicit one-time confirmation", info.target),
						"",
						s.accessMode,
						"",
					); block {
						s.recordEval(ev, false)
					}
				}
			} else {
				s.recordEval(PolicyEvaluation{
					Verdict: VerdictDeny,
					Meta: ToolApprovalMeta{
						Capability: "fs_write",
						Target:     info.target,
						Reason:     fmt.Sprintf("Protected daemon path: modifying %q is not allowed", info.target),
					},
				}, false)
			}
		}
		return // runtime unish.Jail checks dynamic redirections
	}
	if isNullTarget(lit) {
		return
	}
	capKind := "fs_write"
	if r.Op == syntax.RdrIn {
		capKind = "fs_read"
	}
	resolved := resolvePathForPolicy(s.cwd, expandHomePrefix(lit))
	ev := EvaluateFSCheckWithOptions(capKind, "", resolved, lit, s.accessMode, s.workspace, s.brainDir, s.projectReadOnly, s.rules, s.policyOpts)
	if ev.Verdict != VerdictAllow {
		s.recordEval(ev, false)
	}
}

func isNullTarget(p string) bool {
	s := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(p), `\`, `/`))
	switch s {
	case "/dev/null", "nul", "//./nul", "/dev/stdout", "/dev/stderr", "/dev/stdin":
		return true
	}
	return false
}

func expandHomePrefix(p string) string {
	if p == "~" {
		if h, err := filepath.Abs(userHomeOrEmpty()); err == nil && h != "" {
			return h
		}
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if h := userHomeOrEmpty(); h != "" {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

func userHomeOrEmpty() string {
	h, _ := os.UserHomeDir()
	return h
}

func (s *shellWalkState) wordsToArgv(words []*syntax.Word) ([]string, []bool) {
	return wordsToArgvWithVars(words, s.trustedVars)
}

func (s *shellWalkState) wordStaticString(w *syntax.Word) (string, bool) {
	return wordStaticStringWithVars(w, s.trustedVars)
}

func wordsToArgv(words []*syntax.Word) ([]string, []bool) {
	return wordsToArgvWithVars(words, nil)
}

func wordsToArgvWithVars(words []*syntax.Word, vars map[string]string) ([]string, []bool) {
	argv := make([]string, len(words))
	dynamic := make([]bool, len(words))
	for i, w := range words {
		lit, ok := wordStaticStringWithVars(w, vars)
		if ok {
			argv[i] = lit
		} else {
			argv[i] = formatSyntaxNode(w)
			dynamic[i] = true
		}
	}
	return argv, dynamic
}

func isPlainParamWord(w *syntax.Word, wantName string) bool {
	if w == nil || len(w.Parts) != 1 {
		return false
	}
	switch p := w.Parts[0].(type) {
	case *syntax.ParamExp:
		name, ok := isPlainParamExp(p)
		return ok && name == wantName
	case *syntax.DblQuoted:
		if len(p.Parts) != 1 {
			return false
		}
		if pe, ok := p.Parts[0].(*syntax.ParamExp); ok {
			name, ok2 := isPlainParamExp(pe)
			return ok2 && name == wantName
		}
	}
	return false
}

func isPlainParamExp(pe *syntax.ParamExp) (string, bool) {
	if pe == nil || pe.Param == nil || pe.Param.Value == "" {
		return "", false
	}
	if pe.Flags != nil || pe.Excl || pe.Length || pe.Width || pe.IsSet ||
		pe.Split != 0 || pe.GlobSubst != 0 || pe.RcExpand != 0 ||
		pe.NestedParam != nil || pe.Index != nil || len(pe.Modifiers) > 0 ||
		pe.Slice != nil || pe.Repl != nil || pe.Names != 0 || pe.Exp != nil {
		return "", false
	}
	return pe.Param.Value, true
}

func wordStaticString(w *syntax.Word) (string, bool) {
	return wordStaticStringWithVars(w, nil)
}

func wordStaticStringWithVars(w *syntax.Word, vars map[string]string) (string, bool) {
	if w == nil {
		return "", true
	}
	var b strings.Builder
	for _, p := range w.Parts {
		switch x := p.(type) {
		case *syntax.Lit:
			b.WriteString(x.Value)
		case *syntax.SglQuoted:
			b.WriteString(x.Value)
		case *syntax.ParamExp:
			if len(vars) == 0 {
				return "", false
			}
			name, ok := isPlainParamExp(x)
			if !ok {
				return "", false
			}
			val, exists := vars[name]
			if !exists || val == "" || strings.ContainsAny(val, " \t\n*?[") {
				return "", false
			}
			b.WriteString(val)
		case *syntax.DblQuoted:
			for _, dp := range x.Parts {
				switch dx := dp.(type) {
				case *syntax.Lit:
					b.WriteString(dx.Value)
				case *syntax.ParamExp:
					if len(vars) == 0 {
						return "", false
					}
					name, ok := isPlainParamExp(dx)
					if !ok {
						return "", false
					}
					val, exists := vars[name]
					if !exists || val == "" {
						return "", false
					}
					b.WriteString(val)
				default:
					return "", false
				}
			}
		default:
			return "", false
		}
	}
	return b.String(), true
}

func (s *shellWalkState) evalCall(argv []string, dynamic []bool) {
	if len(argv) == 0 {
		return
	}
	// Track literal `cd <dir>` within workspace/brainDir so subsequent commands in
	// `cd sub && git push` resolve relative paths and match `git push` rules cleanly!
	if argv[0] == "cd" {
		s.callCount++
		if len(argv) == 1 {
			// bare `cd` goes to $HOME (outside workspace!)
			home := userHomeOrEmpty()
			if home != "" {
				ev := EvaluateFSCheckWithOptions("fs_read", "", home, "~", s.accessMode, s.workspace, s.brainDir, s.projectReadOnly, s.rules, s.policyOpts)
				s.recordEval(ev, false)
			}
			return
		}
		idx := 1
		if argv[idx] == "--" && idx+1 < len(argv) {
			idx++
		}
		if idx < len(dynamic) && !dynamic[idx] && argv[idx] != "-" {
			targetDir := resolvePathForPolicy(s.cwd, expandHomePrefix(argv[idx]))
			ev := EvaluateFSCheckWithOptions("fs_read", "", targetDir, argv[idx], s.accessMode, s.workspace, s.brainDir, s.projectReadOnly, s.rules, s.policyOpts)
			if ev.Verdict != VerdictAllow {
				s.recordEval(ev, false)
				return
			}
			s.cwd = filepath.Clean(targetDir)
			if eff, _ := MatchRules(s.rules, "fs_read", s.cwd, s.workspace); eff == "allow" {
				s.explicitAllowCount++
			}
		}
		return
	}

	s.callCount++
	s.callArgvs = append(s.callArgvs, argv)
	ev, explicitAllow := evaluateExecArgvCore(argv, dynamic, s.cwd, s.workspace, s.brainDir, s.accessMode, s.projectReadOnly, s.rules, s.policyOpts, s.taintedIndirectBin)
	s.recordEval(ev, explicitAllow)
}

// EvaluateExecArgv classifies a single command argv (both statically from AST
// and dynamically from unish OpExec / qjs spawn).
// Note: when called from mid-execution unish OpExec, accessMode is evaluated
// under "auto" baseline if the shell call itself was already approved pre-tool!
func EvaluateExecArgv(
	argv []string,
	dynamic []bool,
	cwd string,
	workspace string,
	brainDir string,
	accessMode string,
	projectReadOnly bool,
	rules []PermissionRule,
) (PolicyEvaluation, bool) {
	return EvaluateExecArgvWithExtraRO(argv, dynamic, cwd, workspace, brainDir, accessMode, projectReadOnly, rules, nil)
}

// EvaluateExecArgvWithExtraRO is EvaluateExecArgv with optional strictly
// read-only extra roots (e.g. <daemonRoot>/mcp/).
func EvaluateExecArgvWithExtraRO(
	argv []string,
	dynamic []bool,
	cwd string,
	workspace string,
	brainDir string,
	accessMode string,
	projectReadOnly bool,
	rules []PermissionRule,
	extraReadOnlyRoots []string,
) (PolicyEvaluation, bool) {
	return EvaluateExecArgvWithRoots(argv, dynamic, cwd, workspace, brainDir, accessMode, projectReadOnly, rules, extraReadOnlyRoots, nil)
}

// EvaluateExecArgvWithRoots is EvaluateExecArgv with optional strictly
// read-only extra roots and writable extra scratch roots (e.g. Swarm scratch).
func EvaluateExecArgvWithRoots(
	argv []string,
	dynamic []bool,
	cwd string,
	workspace string,
	brainDir string,
	accessMode string,
	projectReadOnly bool,
	rules []PermissionRule,
	extraReadOnlyRoots []string,
	extraScratchRoots []string,
) (PolicyEvaluation, bool) {
	return EvaluateExecArgvWithOptions(argv, dynamic, cwd, workspace, brainDir, accessMode, projectReadOnly, rules, ToolPolicyOptions{
		ExtraReadOnlyRoots: extraReadOnlyRoots,
		ExtraScratchRoots:  extraScratchRoots,
	})
}

// EvaluateExecArgvWithOptions is EvaluateExecArgvWithRoots extended with
// HarnessAssistant / AllowedCLIExe options.
func EvaluateExecArgvWithOptions(
	argv []string,
	dynamic []bool,
	cwd string,
	workspace string,
	brainDir string,
	accessMode string,
	projectReadOnly bool,
	rules []PermissionRule,
	opts ToolPolicyOptions,
) (PolicyEvaluation, bool) {
	return evaluateExecArgvCore(argv, dynamic, cwd, workspace, brainDir, accessMode, projectReadOnly, rules, opts, false)
}

func isInternalDaemonRoleFlag(arg string) bool {
	s := strings.TrimSpace(arg)
	if !strings.HasPrefix(s, "-") {
		return false
	}
	if eq := strings.IndexByte(s, '='); eq > 0 {
		s = s[:eq]
	}
	name := strings.TrimPrefix(strings.TrimPrefix(s, "-"), "-")
	switch name {
	case "runner", "runner-command", "worker", "slot",
		"update-start", "update-end", "update",
		"sh", "sh-c", "js", "js-exec-direct",
		"connect", "stop", "check-only", "migrate-only", "verify-only",
		"version":
		return true
	}
	return false
}

func hasInternalDaemonRoleFlagBeforeDashDash(args []string) (string, bool) {
	for _, a := range args {
		if a == "--" {
			break
		}
		if isInternalDaemonRoleFlag(a) {
			return a, true
		}
	}
	return "", false
}

var allowedHarnessCLISubcommands = map[string]bool{
	"help":     true,
	"cli-help": true,
	"status":   true,
	"paths":    true,
	"doctor":   true,
	"config":   true,
	"sessions": true,
	"session":  true,
	"plugins":  true,
	"plugin":   true,
	"mcp":      true,
	"skills":   true,
	"skill":    true,
	"projects": true,
	"project":  true,
	"logs":     true,
	"docs":     true,
}

// classifyHarnessCLIArgs validates a HarnessAssistant daemon CLI invocation
// against the internal role flag denylist (anywhere before `--`) and the strict
// positive CLI subcommand allowlist, and reports whether the subcommand/action
// is read-only (auto-allowed in "auto" mode) or mutating (requires confirmation).
func classifyHarnessCLIArgs(args []string, dyn []bool) (subcmd string, action string, readOnly bool, denyReason string) {
	if badFlag, found := hasInternalDaemonRoleFlagBeforeDashDash(args); found {
		return "", "", false, fmt.Sprintf("internal daemon role flag %q is forbidden", badFlag)
	}
	if len(args) == 0 {
		return "", "", false, "invoking daemon binary without a CLI subcommand is not allowed"
	}
	isDyn := func(i int) bool {
		return i >= 0 && i < len(dyn) && dyn[i]
	}
	if len(args) == 1 && !isDyn(0) && (args[0] == "-h" || args[0] == "--help") {
		return "help", "", true, ""
	}
	idx := 0
	for idx < len(args) {
		if isDyn(idx) {
			// Dynamic token before subcommand (pre-tool AST): ask, never auto-allow;
			// runtime unish OpExec validates the concrete expanded args before exec.
			return "", "", false, ""
		}
		a := args[idx]
		switch {
		case a == "--json" || a == "-json" || a == "-h" || a == "--help":
			idx++
		case a == "--data-dir" || a == "-data-dir":
			if idx+1 >= len(args) {
				return "", "", false, "missing value for --data-dir"
			}
			idx += 2
		case strings.HasPrefix(a, "--data-dir=") || strings.HasPrefix(a, "-data-dir="):
			idx++
		case strings.HasPrefix(a, "-"):
			return "", "", false, fmt.Sprintf("unsupported daemon flag %q before CLI subcommand", a)
		default:
			goto foundSubcmd
		}
	}
	return "", "", false, "invoking daemon binary without a CLI subcommand is not allowed"

foundSubcmd:
	sub := strings.ToLower(strings.TrimSpace(args[idx]))
	if !allowedHarnessCLISubcommands[sub] {
		return "", "", false, fmt.Sprintf("disallowed daemon CLI subcommand %q", args[idx])
	}
	rest := args[idx+1:]
	restDyn := innerDynOffset(dyn, idx+1)
	isRestDyn := func(i int) bool {
		return i >= 0 && i < len(restDyn) && restDyn[i]
	}

	switch sub {
	case "help", "cli-help", "status", "paths", "logs", "docs":
		return sub, "", true, ""
	case "doctor":
		for i, a := range rest {
			if isRestDyn(i) {
				return "doctor", "", false, ""
			}
			lower := strings.ToLower(strings.TrimSpace(a))
			if lower == "--fix" || lower == "-fix" || strings.HasPrefix(lower, "--fix=") || strings.HasPrefix(lower, "-fix=") {
				return "doctor", "--fix", false, ""
			}
		}
		return "doctor", "", true, ""
	}

	// Grouped subcommands: inspect the first positional action token.
	sawHelp := false
	actIdx := -1
	for i := 0; i < len(rest); i++ {
		if isRestDyn(i) {
			return sub, "", false, ""
		}
		a := rest[i]
		if a == "--" {
			break
		}
		switch {
		case a == "-h" || a == "--help":
			sawHelp = true
		case a == "--json" || a == "-json":
		case a == "--data-dir" || a == "-data-dir":
			i++
		case strings.HasPrefix(a, "--data-dir=") || strings.HasPrefix(a, "-data-dir="):
		case strings.HasPrefix(a, "-"):
			// Unknown leading flag before action; stay conservative unless help.
			return sub, "", false, ""
		default:
			actIdx = i
			goto foundAction
		}
	}
	if sawHelp || len(rest) == 0 {
		return sub, "help", true, ""
	}
	return sub, "", false, ""

foundAction:
	act := strings.ToLower(strings.TrimSpace(rest[actIdx]))
	switch sub {
	case "config":
		return sub, act, act == "show" || act == "get" || act == "validate" || act == "help", ""
	case "sessions", "session":
		return sub, act, act == "list" || act == "show" || act == "inspect" || act == "backup" || act == "export" || act == "help", ""
	case "plugins", "plugin":
		return sub, act, act == "list" || act == "show" || act == "validate" || act == "help", ""
	case "mcp":
		return sub, act, act == "list" || act == "show" || act == "help", ""
	case "skills", "skill":
		return sub, act, act == "list" || act == "show" || act == "builtin" || act == "validate" || act == "help", ""
	case "projects", "project":
		return sub, act, act == "list" || act == "help", ""
	}
	return sub, act, false, ""
}

func isHarnessCLIBinaryToken(arg0 string, opts ToolPolicyOptions, taintedIndirectBin bool) bool {
	if !opts.HarnessAssistant || strings.TrimSpace(arg0) == "" {
		return false
	}
	if opts.AllowedCLIExe != "" && sameBinaryPath(arg0, opts.AllowedCLIExe) {
		return true
	}
	if !taintedIndirectBin {
		trimmed := strings.TrimSpace(arg0)
		switch trimmed {
		case "$INDIRECT_BIN", "${INDIRECT_BIN}", `"$INDIRECT_BIN"`, `"${INDIRECT_BIN}"`:
			return true
		}
	}
	return false
}

func evaluateExecArgvCore(
	argv []string,
	dynamic []bool,
	cwd string,
	workspace string,
	brainDir string,
	accessMode string,
	projectReadOnly bool,
	rules []PermissionRule,
	opts ToolPolicyOptions,
	taintedIndirectBin bool,
) (PolicyEvaluation, bool) {
	extraReadOnlyRoots := opts.ExtraReadOnlyRoots
	extraScratchRoots := opts.ExtraScratchRoots
	if len(argv) == 0 {
		return PolicyEvaluation{Verdict: VerdictAllow}, false
	}
	effectiveCwd := nonEmpty(cwd, workspace)

	// Strip leading VAR=VAL tokens if any, noting dangerous execution env overrides.
	origRawCmd := normalizeExecString(strings.Join(argv, " "))
	dangerousEnvVar := ""
	startIdx := 0
	for startIdx < len(argv) && isEnvAssignToken(argv[startIdx]) {
		if eq := strings.IndexByte(argv[startIdx], '='); eq > 0 {
			k := argv[startIdx][:eq]
			if dangerousEnvVar == "" && isDangerousExecEnvVar(k) {
				dangerousEnvVar = k
			}
		}
		startIdx++
	}
	if startIdx >= len(argv) {
		if dangerousEnvVar != "" && accessMode != "full" {
			return askNonPersistable("exec", origRawCmd, fmt.Sprintf("Setting dangerous execution environment variable %q requires approval", dangerousEnvVar), "high", accessMode, ""), false
		}
		return PolicyEvaluation{Verdict: VerdictAllow}, true
	}
	argv = argv[startIdx:]
	if len(dynamic) >= startIdx {
		dynamic = dynamic[startIdx:]
	} else {
		dynamic = nil
	}

	// Unwrap `env`, `command`, `builtin`, `nohup`, `nice`, `timeout` to inspect inner command!
	innerArgv, innerDyn, usedWrapper, envWrap := unwrapArgvWithDynamic(argv, dynamic)
	if envWrap.dangerousVar != "" && dangerousEnvVar == "" {
		dangerousEnvVar = envWrap.dangerousVar
	}
	if envWrap.hasSplitString {
		// Inspect static words inside `env -S` for ProjectReadOnly or explicit deny rules first.
		splitWords := strings.Fields(envWrap.splitValue)
		if len(splitWords) > 0 {
			subEv, _ := evaluateExecArgvCore(splitWords, nil, effectiveCwd, workspace, brainDir, accessMode, projectReadOnly, rules, opts, taintedIndirectBin)
			if subEv.Verdict == VerdictDeny {
				return subEv, false
			}
		}
		if eff, r := MatchRules(rules, "exec", origRawCmd, workspace); eff == "deny" {
			return denyExec(origRawCmd, r), false
		}
		if accessMode != "full" {
			return askNonPersistable("exec", origRawCmd, "env -S dynamic argument splitting requires explicit approval", "high", accessMode, origRawCmd), false
		}
	}
	var envChdirAsk *PolicyEvaluation
	for _, chdir := range envWrap.chdirs {
		resolvedDir := resolvePathForPolicy(effectiveCwd, expandHomePrefix(chdir))
		evMode := "auto"
		if accessMode == "full" {
			evMode = "full"
		}
		ev := EvaluateFSCheckWithOptions("fs_read", "", resolvedDir, chdir, evMode, workspace, brainDir, projectReadOnly, rules, opts)
		if ev.Verdict == VerdictDeny {
			return ev, false
		}
		if ev.Verdict == VerdictAsk && (accessMode != "full" || ev.sensitiveDaemon || ev.explicitRuleAsk) {
			if envChdirAsk == nil || (!envChdirAsk.sensitiveDaemon && !envChdirAsk.explicitRuleAsk && (ev.sensitiveDaemon || ev.explicitRuleAsk)) {
				cp := ev
				envChdirAsk = &cp
			}
		}
		effectiveCwd = filepath.Clean(resolvedDir)
	}
	if len(innerArgv) == 0 {
		if envChdirAsk != nil {
			return *envChdirAsk, false
		}
		if dangerousEnvVar != "" && accessMode != "full" {
			return askNonPersistable("exec", origRawCmd, fmt.Sprintf("Setting dangerous execution environment variable %q requires approval", dangerousEnvVar), "high", accessMode, ""), false
		}
		return PolicyEvaluation{Verdict: VerdictAllow}, false
	}
	stripIfWrapped := func(ev PolicyEvaluation, exp bool) (PolicyEvaluation, bool) {
		if usedWrapper {
			ev.Meta.ProposedRule = nil
			ev.Meta.CanAllowSession = false
			ev.Meta.CanAllowAlways = false
		}
		return ev, exp
	}

	rawCmdStr := normalizeExecString(strings.Join(innerArgv, " "))
	bin := baseProgName(innerArgv[0])
	baseCmdStr := rawCmdStr
	if bin != "" && strings.ContainsAny(innerArgv[0], `/\`) {
		baseCmdStr = normalizeExecString(strings.Join(append([]string{bin}, innerArgv[1:]...), " "))
	}
	isLocalNonSystemBin := strings.ContainsAny(innerArgv[0], `/\`) && !isStandardSystemBinaryPath(innerArgv[0])

	// 0. HarnessAssistant CLI ($INDIRECT_BIN / AllowedCLIExe) classification:
	//    - Hard-deny internal daemon role flags (--runner, --runner-command, --worker,
	//      --stop, etc.), bare invocations, and non-allowlisted subcommands in ALL modes.
	//    - Auto-allow allowlisted read-only subcommands in "auto" mode.
	//    - Prompt cleanly (VerdictAsk with expanded AllowedCLIExe CallGrants) for
	//      mutating subcommands so approving once never double-prompts at runtime.
	if isHarnessCLIBinaryToken(innerArgv[0], opts, taintedIndirectBin) {
		subcmd, action, readOnly, denyReason := classifyHarnessCLIArgs(innerArgv[1:], innerDynOffset(innerDyn, 1))
		if denyReason != "" {
			return PolicyEvaluation{
				Verdict: VerdictDeny,
				Meta: ToolApprovalMeta{
					Capability: "exec",
					Target:     rawCmdStr,
					Reason:     denyReason,
				},
			}, false
		}
		// Never allow CLI arguments targeting hard-blocked daemon secret files.
		for _, arg := range innerArgv[1:] {
			cand := strings.TrimSpace(arg)
			if cand == "" {
				continue
			}
			if eq := strings.IndexByte(cand, '='); eq > 0 && strings.HasPrefix(cand, "-") {
				cand = strings.TrimSpace(cand[eq+1:])
			}
			lowerCand := strings.ToLower(cand)
			if strings.Contains(lowerCand, "://") {
				if localPath, _, isFileURL := parseFileURLArg(cand); isFileURL {
					if localPath != "" {
						cand = localPath
					}
				} else {
					continue
				}
			}
			resolvedCand := resolvePathForPolicy(effectiveCwd, expandHomePrefix(cand))
			if IsHardBlockedDaemonSecretPath(cand) || IsHardBlockedDaemonSecretPath(resolvedCand) {
				return PolicyEvaluation{
					Verdict:         VerdictDeny,
					sensitiveDaemon: true,
					Meta: ToolApprovalMeta{
						Capability: "fs_read",
						Target:     cand,
						Reason:     fmt.Sprintf("Protected daemon secret path: accessing %q is not allowed", cand),
					},
				}, false
			}
		}

		// Build candidate command strings (expanded AllowedCLIExe + slash form + raw)
		// for rule matching and runtime CallGrants parity.
		var cmdCandidates []string
		addCand := func(s string) {
			s = normalizeExecString(s)
			if s == "" {
				return
			}
			for _, cur := range cmdCandidates {
				if cur == s {
					return
				}
			}
			cmdCandidates = append(cmdCandidates, s)
		}
		addCand(rawCmdStr)
		if opts.AllowedCLIExe != "" {
			addCand(strings.Join(append([]string{opts.AllowedCLIExe}, innerArgv[1:]...), " "))
			addCand(strings.Join(append([]string{filepath.ToSlash(filepath.Clean(opts.AllowedCLIExe))}, innerArgv[1:]...), " "))
		}
		if baseCmdStr != "" {
			addCand(baseCmdStr)
		}
		if origRawCmd != "" {
			addCand(origRawCmd)
		}

		explicitAsk := false
		explicitAskPat := ""
		explicitAllow := false
		for _, cand := range cmdCandidates {
			eff, r := MatchRules(rules, "exec", cand, workspace)
			switch eff {
			case "deny":
				return denyExec(rawCmdStr, r), false
			case "ask":
				explicitAsk = true
				explicitAskPat = r.Pattern
			case "allow":
				if !usedWrapper {
					explicitAllow = true
				}
			}
		}

		if projectReadOnly && !readOnly {
			return PolicyEvaluation{
				Verdict: VerdictDeny,
				Meta: ToolApprovalMeta{
					Capability: "fs_write",
					Target:     rawCmdStr,
					Reason:     fmt.Sprintf("Read-only mode does not permit mutating Harness CLI command %q", strings.TrimSpace(subcmd+" "+action)),
				},
			}, false
		}

		if dangerousEnvVar != "" && accessMode != "full" {
			return askNonPersistable("exec", origRawCmd, fmt.Sprintf("Setting dangerous execution environment variable %q requires approval", dangerousEnvVar), "high", accessMode, ""), false
		}

		var cliGrants []PermissionRule
		if subcmd != "" {
			addGrant := func(pat string) {
				pat = normalizeExecString(pat)
				if pat == "" {
					return
				}
				for _, cur := range cliGrants {
					if cur.Pattern == pat {
						return
					}
				}
				cliGrants = append(cliGrants, PermissionRule{Effect: "allow", Kind: "exec", Pattern: pat})
			}
			addGrant(rawCmdStr)
			if opts.AllowedCLIExe != "" {
				addGrant(strings.Join(append([]string{opts.AllowedCLIExe}, innerArgv[1:]...), " "))
				addGrant(strings.Join(append([]string{filepath.ToSlash(filepath.Clean(opts.AllowedCLIExe))}, innerArgv[1:]...), " "))
			}
		}

		if !explicitAsk && accessMode == "full" {
			if envChdirAsk != nil {
				return *envChdirAsk, false
			}
			return PolicyEvaluation{
				Verdict: VerdictAllow,
				Meta:    ToolApprovalMeta{CallGrants: cliGrants},
			}, true
		}
		if !explicitAsk && explicitAllow {
			if envChdirAsk != nil {
				return stripIfWrapped(*envChdirAsk, false)
			}
			return PolicyEvaluation{
				Verdict: VerdictAllow,
				Meta:    ToolApprovalMeta{CallGrants: cliGrants},
			}, true
		}
		if !explicitAsk && readOnly && subcmd != "" && accessMode == "auto" {
			if envChdirAsk != nil {
				return stripIfWrapped(*envChdirAsk, false)
			}
			return PolicyEvaluation{
				Verdict: VerdictAllow,
				Meta:    ToolApprovalMeta{CallGrants: cliGrants},
			}, false
		}

		label := strings.TrimSpace(subcmd + " " + action)
		reason := fmt.Sprintf("Harness CLI command %q requires confirmation", label)
		risk := "medium"
		if explicitAsk {
			reason = fmt.Sprintf("Permission rule %q requires confirmation before running %s", explicitAskPat, rawCmdStr)
		} else if subcmd == "" {
			reason = "Dynamic Harness CLI command requires confirmation"
			risk = "high"
		} else if !readOnly {
			reason = fmt.Sprintf("Harness CLI mutation %q requires confirmation", label)
			if action == "delete" || action == "repair" || action == "--fix" || subcmd == "config" {
				risk = "high"
			}
		} else if accessMode == "ask" {
			reason = "Ask for approval mode requires confirmation before running Harness CLI"
			risk = "low"
		}
		return PolicyEvaluation{
			Verdict: VerdictAsk,
			Meta: ToolApprovalMeta{
				Capability:      "exec",
				Target:          rawCmdStr,
				Reason:          reason,
				Risk:            risk,
				AccessMode:      accessMode,
				ProposedRule:    nil,
				CanAllowSession: false,
				CanAllowAlways:  false,
				CallGrants:      cliGrants,
			},
		}, false
	}

	// Explicit Deny / Ask rules in PermissionRules / SessionGrants run BEFORE
	// subshell/eval short-circuits so explicit `exec` rules on `sh`, `eval`, or
	// `env ...` (origRawCmd) are never bypassed in any mode.
	var explicitExecAsk *PolicyEvaluation
	checkExecRule := func(cmd string) (PolicyEvaluation, bool) {
		eff, r := MatchRules(rules, "exec", cmd, workspace)
		if eff == "deny" {
			return denyExec(cmd, r), true
		}
		if eff == "ask" && explicitExecAsk == nil {
			ev := askNonPersistable("exec", cmd, fmt.Sprintf("Command %q requires approval by permission rule %q", cmd, r.Pattern), "medium", accessMode, cmd)
			ev.explicitRuleAsk = true
			explicitExecAsk = &ev
		}
		return PolicyEvaluation{}, false
	}
	if ev, denied := checkExecRule(rawCmdStr); denied {
		return ev, false
	}
	if baseCmdStr != rawCmdStr {
		if ev, denied := checkExecRule(baseCmdStr); denied {
			return ev, false
		}
	}
	if origRawCmd != rawCmdStr {
		if ev, denied := checkExecRule(origRawCmd); denied {
			return ev, false
		}
	}

	applyDeferredAsks := func(ev PolicyEvaluation, exp bool) (PolicyEvaluation, bool) {
		if ev.Verdict != VerdictAllow {
			return ev, exp
		}
		if envChdirAsk != nil {
			return stripIfWrapped(*envChdirAsk, false)
		}
		if explicitExecAsk != nil {
			return stripIfWrapped(*explicitExecAsk, false)
		}
		if envWrap.usedExec && accessMode != "full" {
			return askNonPersistable("exec", origRawCmd, "Dynamic shell exec execution requires explicit approval", "high", accessMode, origRawCmd), false
		}
		return ev, exp
	}

	// Handle `sh -c <lit>` / `bash -c <lit>` / `unish -c <lit>`: inspect inner script
	// first for hard Deny (e.g. ProjectReadOnly or Deny rules), and require explicit
	// one-shot approval before spawning a subshell binary outside full mode!
	if isShellInterpreterBinary(bin) {
		if script, ok := extractShellDashC(bin, innerArgv[1:], innerDynOffset(innerDyn, 1)); ok {
			subMode := "auto"
			if accessMode == "full" {
				subMode = "full"
			}
			sub := EvaluateShellCommandWithOptions(script, effectiveCwd, workspace, brainDir, subMode, projectReadOnly, rules, opts)
			if sub.Verdict == VerdictDeny {
				return sub, false
			}
			if accessMode == "full" {
				if sub.Verdict == VerdictAsk && (sub.sensitiveDaemon || sub.pipeCodeSink || sub.explicitRuleAsk) {
					sub.Meta.ProposedRule = nil
					sub.Meta.CanAllowSession = false
					sub.Meta.CanAllowAlways = false
					return sub, false
				}
				return applyDeferredAsks(PolicyEvaluation{Verdict: VerdictAllow}, true)
			}
			if sub.Verdict == VerdictAsk {
				sub.Meta.ProposedRule = nil
				sub.Meta.CanAllowSession = false
				sub.Meta.CanAllowAlways = false
				return sub, false
			}
			return askNonPersistable("exec", rawCmdStr, fmt.Sprintf("Executing subshell %s requires explicit approval", bin), "medium", accessMode, rawCmdStr), false
		}
	}

	// Handle static `eval <script>` recursively so pipe-to-interpreter,
	// sensitive daemon reads/writes, and deny/ask rules cannot be bypassed via eval.
	if bin == "eval" && len(innerArgv) > 1 {
		evalArgs := innerArgv[1:]
		evalDyn := innerDynOffset(innerDyn, 1)
		if len(evalArgs) > 0 && evalArgs[0] == "--" {
			evalArgs = evalArgs[1:]
			evalDyn = innerDynOffset(evalDyn, 1)
		}
		allStatic := true
		for i := range evalArgs {
			if i < len(evalDyn) && evalDyn[i] {
				allStatic = false
				break
			}
		}
		if allStatic && len(evalArgs) > 0 {
			script := strings.TrimSpace(strings.Join(evalArgs, " "))
			if script != "" {
				subMode := "auto"
				if accessMode == "full" {
					subMode = "full"
				}
				sub := EvaluateShellCommandWithOptions(script, effectiveCwd, workspace, brainDir, subMode, projectReadOnly, rules, opts)
				if sub.Verdict == VerdictDeny {
					return sub, false
				}
				if sub.Verdict == VerdictAsk && (sub.sensitiveDaemon || sub.pipeCodeSink || sub.explicitRuleAsk) {
					sub.Meta.ProposedRule = nil
					sub.Meta.CanAllowSession = false
					sub.Meta.CanAllowAlways = false
					sub.Meta.AccessMode = accessMode
					return sub, false
				}
			}
		}
	}

	// 1. ProjectReadOnly check BEFORE allow rules and BEFORE full-mode short-circuit:
	// read-only / plan / explore sessions never mutate the project workspace.
	if projectReadOnly {
		if reason := checkReadOnlyArgvViolation(bin, innerArgv, innerDyn, effectiveCwd, workspace, brainDir, extraScratchRoots); reason != "" {
			return PolicyEvaluation{
				Verdict: VerdictDeny,
				Meta: ToolApprovalMeta{
					Capability: "fs_write",
					Target:     rawCmdStr,
					Reason:     reason,
				},
			}, false
		}
	}

	// 3. Explicit Allow rules (NEVER matching non-persistable dangerous wrappers like eval/sudo,
	// and local/writable-root binaries only match path-qualified or wildcard rules).
	explicitExecAllowed := false
	if explicitExecAsk == nil && !usedWrapper && !isShellInterpreterBinary(bin) && bin != "sudo" && bin != "su" && bin != "doas" {
		if eff, r := MatchRules(rules, "exec", rawCmdStr, workspace); eff == "allow" {
			if !isLocalNonSystemBin || strings.ContainsAny(r.Pattern, `/\*`) {
				explicitExecAllowed = true
			}
		} else if !isLocalNonSystemBin && baseCmdStr != rawCmdStr {
			if eff, _ := MatchRules(rules, "exec", baseCmdStr, workspace); eff == "allow" {
				explicitExecAllowed = true
			}
		}
	}

	// 4. Full mode allows everything not explicitly denied above — except cloud
	// metadata SSRF (via curl/wget or direct network tools), ProjectReadOnly
	// output writes, extraReadOnlyRoots write/symlink-escape violations, and
	// protected daemon path writes (VerdictDeny) / reads (VerdictAsk), which
	// remain enforced in every mode.
	if accessMode == "full" {
		var fullAsk *PolicyEvaluation
		recordFullAsk := func(ev PolicyEvaluation) {
			if fullAsk == nil || (!fullAsk.sensitiveDaemon && ev.sensitiveDaemon) {
				cp := ev
				fullAsk = &cp
			}
		}
		if bin == "curl" || bin == "wget" {
			ev, _ := evalCurlWgetCommand(bin, innerArgv, innerDyn, effectiveCwd, workspace, brainDir, accessMode, projectReadOnly, rules, true, opts)
			if ev.Verdict == VerdictDeny {
				return ev, false
			}
			if ev.Verdict == VerdictAsk && (ev.sensitiveDaemon || ev.pipeCodeSink || ev.explicitRuleAsk) {
				recordFullAsk(ev)
			}
		} else if metaHost := argvCloudMetadataTarget(bin, innerArgv); metaHost != "" {
			return PolicyEvaluation{
				Verdict: VerdictDeny,
				Meta: ToolApprovalMeta{
					Capability: "net",
					Target:     metaHost,
					Reason:     fmt.Sprintf("Cloud metadata endpoint %q is blocked", metaHost),
				},
			}, false
		}
		switch bin {
		case "curl", "wget":
			// Already evaluated by evalCurlWgetCommand above (outFiles, inFiles, file:// URLs, and network policy).
		case "rm", "rmdir", "del", "shred":
			if ev := evalRmCommand(bin, innerArgv, innerDyn, effectiveCwd, workspace, brainDir, accessMode, projectReadOnly, rules, opts); ev.Verdict == VerdictDeny {
				return ev, false
			} else if ev.Verdict == VerdictAsk && (ev.sensitiveDaemon || ev.pipeCodeSink || ev.explicitRuleAsk) {
				recordFullAsk(ev)
			}
		case "git":
			if ev, _ := evalGitCommand(innerArgv, innerDyn, effectiveCwd, workspace, brainDir, accessMode, projectReadOnly, rules, true, opts); ev.Verdict == VerdictDeny {
				return ev, false
			} else if ev.Verdict == VerdictAsk && (ev.sensitiveDaemon || ev.pipeCodeSink || ev.explicitRuleAsk) {
				recordFullAsk(ev)
			}
		default:
			if pathEv := checkArgvPaths(bin, innerArgv, innerDyn, effectiveCwd, workspace, brainDir, "full", projectReadOnly, rules, commandWritesPaths(bin, innerArgv[1:]), opts); pathEv != nil {
				if pathEv.Verdict == VerdictDeny {
					return *pathEv, false
				}
				if pathEv.Verdict == VerdictAsk && (pathEv.sensitiveDaemon || pathEv.pipeCodeSink || pathEv.explicitRuleAsk) {
					recordFullAsk(*pathEv)
				}
			}
		}
		if mention, ok := argvMentionsSensitiveDaemonPath(bin, innerArgv[1:], effectiveCwd, brainDir, extraReadOnlyRoots, extraScratchRoots); ok {
			if ev, block := sensitiveDaemonReadEval(
				opts,
				mention,
				fmt.Sprintf("Command %q references protected daemon path and requires explicit one-time confirmation", bin),
				fmt.Sprintf("Command %q references protected daemon path and is denied by host security settings", bin),
				accessMode,
				rawCmdStr,
			); block {
				if ev.Verdict == VerdictDeny {
					return ev, false
				}
				recordFullAsk(ev)
			}
		}
		if fullAsk != nil {
			return *fullAsk, false
		}
		if envChdirAsk != nil {
			return *envChdirAsk, false
		}
		if explicitExecAsk != nil {
			return *explicitExecAsk, false
		}
		return PolicyEvaluation{Verdict: VerdictAllow}, true
	}

	if dangerousEnvVar != "" {
		return askNonPersistable("exec", origRawCmd, fmt.Sprintf("Setting dangerous execution environment variable %q requires approval", dangerousEnvVar), "high", accessMode, ""), false
	}

	if metaHost := argvCloudMetadataTarget(bin, innerArgv); metaHost != "" {
		return PolicyEvaluation{
			Verdict: VerdictDeny,
			Meta: ToolApprovalMeta{
				Capability: "net",
				Target:     metaHost,
				Reason:     fmt.Sprintf("Cloud metadata endpoint %q is blocked", metaHost),
			},
		}, false
	}

	// 5. Local or writable-root executable (`./build.sh` or spoofed `$PWD/git`) MUST NOT
	// masquerade as a trusted system binary (`git`, `go`, `ls`, etc.)!
	if isLocalNonSystemBin {
		if explicitExecAllowed {
			pathAsk := checkArgvPaths(bin, innerArgv, innerDyn, effectiveCwd, workspace, brainDir, accessMode, projectReadOnly, rules, true, opts)
			if pathAsk != nil && pathAsk.Verdict == VerdictDeny {
				return stripIfWrapped(*pathAsk, false)
			}
			if mention, ok := argvMentionsSensitiveDaemonPath(bin, innerArgv[1:], effectiveCwd, brainDir, extraReadOnlyRoots, extraScratchRoots); ok {
				if ev, block := sensitiveDaemonReadEval(
					opts,
					mention,
					fmt.Sprintf("Command %q references protected daemon path and requires explicit one-time confirmation", bin),
					fmt.Sprintf("Command %q references protected daemon path and is denied by host security settings", bin),
					accessMode,
					rawCmdStr,
				); block {
					if ev.Verdict == VerdictDeny || pathAsk == nil || (!pathAsk.sensitiveDaemon && ev.sensitiveDaemon) {
						return stripIfWrapped(ev, false)
					}
				}
			}
			if pathAsk != nil {
				return stripIfWrapped(*pathAsk, false)
			}
			return PolicyEvaluation{
				Verdict: VerdictAllow,
				Meta: ToolApprovalMeta{
					CallGrants: []PermissionRule{{Effect: "allow", Kind: "exec", Pattern: rawCmdStr}},
				},
			}, true
		}
		var prop *PermissionRule
		ok := false
		if strings.HasPrefix(innerArgv[0], "./") || strings.HasPrefix(innerArgv[0], `.\\`) {
			prop, ok = ProposeExecRule(innerArgv)
		}
		if usedWrapper {
			prop, ok = nil, false
		}
		return PolicyEvaluation{
			Verdict: VerdictAsk,
			Meta: ToolApprovalMeta{
				Capability:      "exec",
				Target:          rawCmdStr,
				Reason:          fmt.Sprintf("Executing local script/binary %s requires approval", innerArgv[0]),
				Risk:            "medium",
				AccessMode:      accessMode,
				ProposedRule:    prop,
				CanAllowSession: ok,
				CanAllowAlways:  ok,
				CallGrants:      []PermissionRule{{Effect: "allow", Kind: "exec", Pattern: rawCmdStr}},
			},
		}, false
	}

	// 6. Privilege escalation / non-persistable wrappers / eval / xargs.
	switch bin {
	case "sudo", "su", "doas", "pkexec", "runas":
		return askNonPersistable("exec", rawCmdStr, fmt.Sprintf("Privilege escalation (%s) requires explicit approval", bin), "high", accessMode, rawCmdStr), false
	case "eval", "exec":
		return askNonPersistable("exec", rawCmdStr, fmt.Sprintf("Dynamic shell %s execution requires explicit approval", bin), "high", accessMode, rawCmdStr), false
	case "sh", "bash", "zsh", "dash", "ksh", "ash", "fish", "unish", "cmd", "powershell", "pwsh":
		return askNonPersistable("exec", rawCmdStr, fmt.Sprintf("Executing subshell %s requires explicit approval", bin), "medium", accessMode, rawCmdStr), false
	case "xargs":
		sub := extractXargsSubcommand(innerArgv[1:])
		if len(sub) == 0 || !isSafeXargsTarget(baseProgName(sub[0])) {
			return askNonPersistable("exec", rawCmdStr, "xargs executing external/mutating commands requires approval", "high", accessMode, rawCmdStr), false
		}
	}

	// 7. Inspect specific high-signal commands (rm, git, curl/wget, kill).
	switch bin {
	case "rm", "rmdir", "del", "shred":
		ev := evalRmCommand(bin, innerArgv, innerDyn, effectiveCwd, workspace, brainDir, accessMode, projectReadOnly, rules, opts)
		return applyDeferredAsks(stripIfWrapped(ev, ev.Verdict == VerdictAllow && explicitExecAllowed))

	case "git":
		ev, exp := evalGitCommand(innerArgv, innerDyn, effectiveCwd, workspace, brainDir, accessMode, projectReadOnly, rules, explicitExecAllowed, opts)
		return applyDeferredAsks(stripIfWrapped(ev, exp))

	case "curl", "wget":
		ev, exp := evalCurlWgetCommand(bin, innerArgv, innerDyn, effectiveCwd, workspace, brainDir, accessMode, projectReadOnly, rules, explicitExecAllowed, opts)
		return applyDeferredAsks(stripIfWrapped(ev, exp))

	case "kill", "pkill", "killall", "taskkill":
		if bin == "kill" && allKillTargetsAreShellJobs(innerArgv[1:]) {
			return applyDeferredAsks(PolicyEvaluation{Verdict: VerdictAllow}, explicitExecAllowed)
		}
		return askNonPersistable("exec", rawCmdStr, fmt.Sprintf("Signaling host processes (%s) requires approval", bin), "high", accessMode, rawCmdStr), false
	}

	// 8. If an explicit exec allow rule matched, still verify literal path arguments don't escape
	// workspace without a path rule!
	if explicitExecAllowed {
		pathAsk := checkArgvPaths(bin, innerArgv, innerDyn, effectiveCwd, workspace, brainDir, accessMode, projectReadOnly, rules, commandWritesPaths(bin, innerArgv[1:]), opts)
		if pathAsk != nil && pathAsk.Verdict == VerdictDeny {
			return stripIfWrapped(*pathAsk, false)
		}
		if mention, ok := argvMentionsSensitiveDaemonPath(bin, innerArgv[1:], effectiveCwd, brainDir, extraReadOnlyRoots, extraScratchRoots); ok {
			if ev, block := sensitiveDaemonReadEval(
				opts,
				mention,
				fmt.Sprintf("Command %q references protected daemon path and requires explicit one-time confirmation", bin),
				fmt.Sprintf("Command %q references protected daemon path and is denied by host security settings", bin),
				accessMode,
				rawCmdStr,
			); block {
				if ev.Verdict == VerdictDeny || pathAsk == nil || (!pathAsk.sensitiveDaemon && ev.sensitiveDaemon) {
					return stripIfWrapped(ev, false)
				}
			}
		}
		if pathAsk != nil {
			return stripIfWrapped(*pathAsk, false)
		}
		return PolicyEvaluation{
			Verdict: VerdictAllow,
			Meta: ToolApprovalMeta{
				CallGrants: []PermissionRule{{Effect: "allow", Kind: "exec", Pattern: rawCmdStr}},
			},
		}, true
	}

	// 9. Check safe auto-mode builtins & dev toolchains!
	safe, riskReason, riskLevel := isSafeAutoCommand(bin, innerArgv[1:])
	if !safe {
		// Hard-deny path violations (protected daemon writes, read-only roots,
		// scratch/RO symlink escapes, explicit fs deny rules) and sensitive daemon
		// path reads MUST win over a generic exec approval prompt.
		var pathSensitiveAsk *PolicyEvaluation
		if pathEv := checkArgvPaths(bin, innerArgv, innerDyn, effectiveCwd, workspace, brainDir, accessMode, projectReadOnly, rules, commandWritesPaths(bin, innerArgv[1:]), opts); pathEv != nil {
			if pathEv.Verdict == VerdictDeny {
				return stripIfWrapped(*pathEv, false)
			}
			if pathEv.Verdict == VerdictAsk && pathEv.sensitiveDaemon {
				pathSensitiveAsk = pathEv
			}
		}
		if mention, ok := argvMentionsSensitiveDaemonPath(bin, innerArgv[1:], effectiveCwd, brainDir, extraReadOnlyRoots, extraScratchRoots); ok {
			if ev, block := sensitiveDaemonReadEval(
				opts,
				mention,
				fmt.Sprintf("Command %q references protected daemon path and requires explicit one-time confirmation", bin),
				fmt.Sprintf("Command %q references protected daemon path and is denied by host security settings", bin),
				accessMode,
				rawCmdStr,
			); block {
				if ev.Verdict == VerdictDeny || pathSensitiveAsk == nil {
					return stripIfWrapped(ev, false)
				}
			}
		}
		if pathSensitiveAsk != nil {
			return stripIfWrapped(*pathSensitiveAsk, false)
		}
		prop, ok := ProposeExecRule(innerArgv)
		if usedWrapper {
			prop, ok = nil, false
		}
		if riskReason == "" {
			riskReason = "Executing external command requires approval"
		}
		if riskLevel == "" {
			riskLevel = "medium"
		}
		return PolicyEvaluation{
			Verdict: VerdictAsk,
			Meta: ToolApprovalMeta{
				Capability:      "exec",
				Target:          rawCmdStr,
				Reason:          riskReason,
				Risk:            riskLevel,
				AccessMode:      accessMode,
				ProposedRule:    prop,
				CanAllowSession: ok,
				CanAllowAlways:  ok,
				CallGrants:      []PermissionRule{{Effect: "allow", Kind: "exec", Pattern: rawCmdStr}},
			},
		}, false
	}

	// 10. Even for safe commands (`cat`, `cp`, `sed`, `awk`, `rg`, `go test`, etc.),
	// check literal path arguments AND sensitive daemon path mentions (e.g. inline
	// `awk`/`sed` scripts referencing `~/.indirect-code/admin-ipc.json`).
	pathAsk := checkArgvPaths(bin, innerArgv, innerDyn, effectiveCwd, workspace, brainDir, accessMode, projectReadOnly, rules, commandWritesPaths(bin, innerArgv[1:]), opts)
	if pathAsk != nil && pathAsk.Verdict == VerdictDeny {
		return stripIfWrapped(*pathAsk, false)
	}
	if mention, ok := argvMentionsSensitiveDaemonPath(bin, innerArgv[1:], effectiveCwd, brainDir, extraReadOnlyRoots, extraScratchRoots); ok {
		if ev, block := sensitiveDaemonReadEval(
			opts,
			mention,
			fmt.Sprintf("Command %q references protected daemon path and requires explicit one-time confirmation", bin),
			fmt.Sprintf("Command %q references protected daemon path and is denied by host security settings", bin),
			accessMode,
			rawCmdStr,
		); block {
			if ev.Verdict == VerdictDeny || pathAsk == nil || (!pathAsk.sensitiveDaemon && ev.sensitiveDaemon) {
				return stripIfWrapped(ev, false)
			}
		}
	}
	if pathAsk != nil {
		return stripIfWrapped(*pathAsk, false)
	}
	if envChdirAsk != nil {
		return stripIfWrapped(*envChdirAsk, false)
	}
	if explicitExecAsk != nil {
		return stripIfWrapped(*explicitExecAsk, false)
	}
	if envWrap.usedExec {
		return askNonPersistable("exec", origRawCmd, "Dynamic shell exec execution requires explicit approval", "high", accessMode, origRawCmd), false
	}

	return PolicyEvaluation{
		Verdict: VerdictAllow,
		Meta: ToolApprovalMeta{
			CallGrants: []PermissionRule{{Effect: "allow", Kind: "exec", Pattern: rawCmdStr}},
		},
	}, false
}

func denyExec(target string, r PermissionRule) PolicyEvaluation {
	return PolicyEvaluation{
		Verdict: VerdictDeny,
		Meta: ToolApprovalMeta{
			Capability: "exec",
			Target:     target,
			Reason:     fmt.Sprintf("Command %q blocked by permission rule %q", target, r.Pattern),
		},
	}
}

func askNonPersistable(capKind, target, reason, risk, accessMode, callExec string) PolicyEvaluation {
	var grants []PermissionRule
	if callExec != "" {
		grants = []PermissionRule{{Effect: "allow", Kind: "exec", Pattern: callExec}}
	}
	return PolicyEvaluation{
		Verdict: VerdictAsk,
		Meta: ToolApprovalMeta{
			Capability:      capKind,
			Target:          target,
			Reason:          reason,
			Risk:            risk,
			AccessMode:      accessMode,
			ProposedRule:    nil,
			CanAllowSession: false,
			CanAllowAlways:  false,
			CallGrants:      grants,
		},
	}
}

type envWrapperInfo struct {
	dangerousVar   string
	hasSplitString bool
	splitValue     string
	chdirs         []string
	usedExec       bool
}

func unwrapArgvWithDynamic(argv []string, dyn []bool) ([]string, []bool, bool, envWrapperInfo) {
	usedNonPersist := false
	var info envWrapperInfo
	curA, curD := argv, dyn
	for len(curA) > 0 {
		for len(curA) > 0 && isEnvAssignToken(curA[0]) {
			if eq := strings.IndexByte(curA[0], '='); eq > 0 {
				k := curA[0][:eq]
				if info.dangerousVar == "" && isDangerousExecEnvVar(k) {
					info.dangerousVar = k
				}
			}
			curA = curA[1:]
			curD = innerDynOffset(curD, 1)
		}
		if len(curA) == 0 {
			break
		}
		bin := baseProgName(curA[0])
		switch bin {
		case "env":
			i := 1
			for i < len(curA) {
				a := curA[i]
				if a == "--" {
					i++
					break
				}
				if a == "-" {
					// POSIX/GNU/BSD `env - COMMAND` is an alias for `env -i COMMAND`,
					// except after `-S` (e.g. `env -S 'bun run' -`) or when `-` is trailing.
					if info.hasSplitString || i+1 >= len(curA) {
						break
					}
					i++
					continue
				}
				if a == "--split-string" {
					info.hasSplitString = true
					if i+1 < len(curA) {
						info.splitValue = curA[i+1]
						i += 2
					} else {
						i++
					}
					continue
				}
				if strings.HasPrefix(a, "--split-string=") {
					info.hasSplitString = true
					info.splitValue = strings.TrimPrefix(a, "--split-string=")
					i++
					continue
				}
				if a == "--chdir" && i+1 < len(curA) {
					info.chdirs = append(info.chdirs, curA[i+1])
					i += 2
					continue
				}
				if strings.HasPrefix(a, "--chdir=") {
					info.chdirs = append(info.chdirs, strings.TrimPrefix(a, "--chdir="))
					i++
					continue
				}
				if a == "--unset" && i+1 < len(curA) {
					i += 2
					continue
				}
				if strings.HasPrefix(a, "--") {
					i++
					continue
				}
				if strings.HasPrefix(a, "-") && len(a) > 1 {
					// Parse short-flag clusters char-by-char (e.g. `-iS`, `-iC`, `-iu`).
					flags := a[1:]
					consumedNext := false
					for j := 0; j < len(flags); j++ {
						switch flags[j] {
						case 'S':
							info.hasSplitString = true
							if j+1 < len(flags) {
								info.splitValue = flags[j+1:]
							} else if i+1 < len(curA) {
								info.splitValue = curA[i+1]
								consumedNext = true
							}
							j = len(flags)
						case 'C':
							if j+1 < len(flags) {
								info.chdirs = append(info.chdirs, flags[j+1:])
							} else if i+1 < len(curA) {
								info.chdirs = append(info.chdirs, curA[i+1])
								consumedNext = true
							}
							j = len(flags)
						case 'u':
							if j+1 < len(flags) {
								// attached var name
							} else if i+1 < len(curA) {
								consumedNext = true
							}
							j = len(flags)
						}
					}
					if consumedNext {
						i += 2
					} else {
						i++
					}
					continue
				}
				if isEnvAssignToken(a) {
					if eq := strings.IndexByte(a, '='); eq > 0 {
						k := a[:eq]
						if info.dangerousVar == "" && isDangerousExecEnvVar(k) {
							info.dangerousVar = k
						}
					}
					i++
					continue
				}
				break
			}
			if i >= len(curA) {
				// bare `env` prints environment
				return curA, curD, false, info
			}
			usedNonPersist = true
			curA = curA[i:]
			curD = innerDynOffset(curD, i)
		case "command", "builtin":
			if len(curA) > 1 && (curA[1] == "-v" || curA[1] == "-V") {
				return curA, curD, false, info
			}
			i := 1
			for i < len(curA) && strings.HasPrefix(curA[i], "-") {
				i++
			}
			if i >= len(curA) {
				return curA, curD, false, info
			}
			usedNonPersist = true
			curA = curA[i:]
			curD = innerDynOffset(curD, i)
		case "nohup":
			if len(curA) <= 1 {
				return curA, curD, true, info
			}
			usedNonPersist = true
			curA = curA[1:]
			curD = innerDynOffset(curD, 1)
		case "nice":
			i := 1
			if i < len(curA) && strings.HasPrefix(curA[i], "-") {
				if curA[i] == "-n" && i+1 < len(curA) {
					i += 2
				} else {
					i++
				}
			}
			if i >= len(curA) {
				return curA, curD, false, info
			}
			curA = curA[i:]
			curD = innerDynOffset(curD, i)
		case "exec":
			i := 1
			for i < len(curA) && strings.HasPrefix(curA[i], "-") {
				if curA[i] == "--" {
					i++
					break
				}
				if curA[i] == "-a" && i+1 < len(curA) {
					i += 2
				} else {
					i++
				}
			}
			if i >= len(curA) {
				return curA, curD, false, info
			}
			usedNonPersist = true
			info.usedExec = true
			curA = curA[i:]
			curD = innerDynOffset(curD, i)
		case "stdbuf":
			i := 1
			for i < len(curA) && strings.HasPrefix(curA[i], "-") {
				if curA[i] == "--" {
					i++
					break
				}
				if (curA[i] == "-i" || curA[i] == "-o" || curA[i] == "-e" || curA[i] == "--input" || curA[i] == "--output" || curA[i] == "--error") && i+1 < len(curA) {
					i += 2
				} else {
					i++
				}
			}
			if i >= len(curA) {
				return curA, curD, false, info
			}
			usedNonPersist = true
			curA = curA[i:]
			curD = innerDynOffset(curD, i)
		case "timeout":
			i := 1
			for i < len(curA) && strings.HasPrefix(curA[i], "-") {
				if (curA[i] == "-k" || curA[i] == "-s") && i+1 < len(curA) {
					i += 2
				} else {
					i++
				}
			}
			if i+1 >= len(curA) {
				return curA, curD, false, info
			}
			curA = curA[i+1:]
			curD = innerDynOffset(curD, i+1)
		default:
			return curA, curD, usedNonPersist, info
		}
	}
	return curA, curD, usedNonPersist, info
}

func innerDynOffset(dyn []bool, off int) []bool {
	if len(dyn) <= off {
		return nil
	}
	return dyn[off:]
}

func extractShellDashC(bin string, args []string, dyn []bool) (string, bool) {
	if !isShellInterpreterBinary(bin) {
		return "", false
	}
	if bin == "cmd" {
		for i := 0; i < len(args); i++ {
			if strings.EqualFold(args[i], "/c") {
				if i+1 >= len(args) {
					return "", false
				}
				for j := i + 1; j < len(args); j++ {
					if j < len(dyn) && dyn[j] {
						return "", false
					}
				}
				return strings.Join(args[i+1:], " "), true
			}
		}
		return "", false
	}
	seenC := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" || a == "-" {
			if seenC && i+1 < len(args) && (len(dyn) <= i+1 || !dyn[i+1]) {
				return args[i+1], true
			}
			return "", false
		}
		if a == "--sh-c" {
			if i+1 < len(args) && (len(dyn) <= i+1 || !dyn[i+1]) {
				return args[i+1], true
			}
			return "", false
		}
		if a == "-c" {
			seenC = true
			continue
		}
		if a == "--rcfile" || a == "--init-file" {
			i++
			continue
		}
		if strings.HasPrefix(a, "--") {
			continue
		}
		if (strings.HasPrefix(a, "-") || strings.HasPrefix(a, "+")) && len(a) > 1 {
			isMinus := strings.HasPrefix(a, "-")
			extraValues := 0
			for _, ch := range a[1:] {
				if isMinus && ch == 'c' {
					seenC = true
				} else if ch == 'o' || ch == 'O' {
					extraValues++
				}
			}
			if extraValues > 0 {
				i += extraValues
			}
			continue
		}
		if seenC {
			if len(dyn) <= i || !dyn[i] {
				return a, true
			}
			return "", false
		}
		return "", false
	}
	return "", false
}

func extractXargsSubcommand(args []string) []string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return args[i+1:]
		}
		if strings.HasPrefix(a, "-") {
			switch a {
			case "-I", "-L", "-n", "-P", "-s", "-d", "-E", "-a":
				i++
			}
			continue
		}
		return args[i:]
	}
	return []string{"echo"}
}

func isSafeXargsTarget(bin string) bool {
	switch bin {
	case "echo", "printf", "cat", "head", "tail", "wc", "ls", "stat", "file",
		"grep", "egrep", "fgrep", "rg", "jq", "sha256sum", "sha1sum", "md5sum", "shasum", "dirname", "basename":
		return true
	default:
		return false
	}
}

func evalRmCommand(
	bin string,
	argv []string,
	dyn []bool,
	cwd, workspace, brainDir, accessMode string,
	projectReadOnly bool,
	rules []PermissionRule,
	opts ToolPolicyOptions,
) PolicyEvaluation {
	rawCmd := normalizeExecString(strings.Join(argv, " "))
	recursive := false
	var targets []string
	var targetDyn []bool
	pastDash := false
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		isDyn := i < len(dyn) && dyn[i]
		if !pastDash && a == "--" {
			pastDash = true
			continue
		}
		if !pastDash && strings.HasPrefix(a, "-") && len(a) > 1 {
			if a == "--recursive" {
				recursive = true
			} else if !strings.HasPrefix(a, "--") {
				if strings.ContainsAny(a[1:], "rR") {
					recursive = true
				}
			}
			continue
		}
		targets = append(targets, a)
		targetDyn = append(targetDyn, isDyn)
	}

	// Check paths first (catches ProjectReadOnly hard block and outside-workspace paths).
	// Scan ALL targets so a later VerdictDeny (e.g. sensitive daemon write) always wins
	// over an earlier VerdictAsk.
	fsEvalMode := "auto"
	if accessMode == "full" {
		fsEvalMode = "full"
	}
	var grantRules []PermissionRule
	grantRules = append(grantRules, PermissionRule{Effect: "allow", Kind: "exec", Pattern: rawCmd})
	var firstAsk *PolicyEvaluation
	recordAsk := func(ev PolicyEvaluation) {
		if firstAsk == nil || (!firstAsk.sensitiveDaemon && !firstAsk.explicitRuleAsk && (ev.sensitiveDaemon || ev.explicitRuleAsk)) {
			cp := ev
			firstAsk = &cp
		}
	}
	for i, t := range targets {
		if targetDyn[i] {
			recordAsk(askNonPersistable("fs_write", rawCmd, "Deleting dynamically expanded paths requires approval", "high", accessMode, rawCmd))
			continue
		}
		resolved := resolvePathForPolicy(cwd, expandHomePrefix(t))
		ev := EvaluateFSCheckWithOptions("fs_write", "", resolved, t, fsEvalMode, workspace, brainDir, projectReadOnly, rules, opts)
		if ev.Verdict == VerdictDeny {
			return ev
		}
		grantRules = append(grantRules, PermissionRule{Effect: "allow", Kind: "fs_write", Pattern: filepath.ToSlash(resolved)})
		if ev.Verdict == VerdictAsk {
			res := askNonPersistable("fs_write", resolved, fmt.Sprintf("Deleting %q requires explicit approval", t), "high", accessMode, rawCmd)
			res.sensitiveDaemon = ev.sensitiveDaemon
			res.explicitRuleAsk = ev.explicitRuleAsk
			res.Meta.GuardKind = ev.Meta.GuardKind
			recordAsk(res)
			continue
		}
		if t == "." || t == "*" || t == "./*" || strings.HasSuffix(t, "/*") || samePathPlatform(resolved, workspace) {
			recordAsk(askNonPersistable("fs_write", rawCmd, "Bulk deletion requires explicit approval", "high", accessMode, rawCmd))
		}
	}
	if firstAsk != nil {
		firstAsk.Meta.CallGrants = grantRules
		return *firstAsk
	}

	if recursive || bin == "shred" {
		res := askNonPersistable("fs_write", rawCmd, "Recursive deletion requires explicit approval", "high", accessMode, rawCmd)
		res.Meta.CallGrants = grantRules
		return res
	}

	return PolicyEvaluation{
		Verdict: VerdictAllow,
		Meta:    ToolApprovalMeta{CallGrants: grantRules},
	}
}

func evalGitCommand(
	argv []string,
	dyn []bool,
	cwd, workspace, brainDir, accessMode string,
	projectReadOnly bool,
	rules []PermissionRule,
	explicitExecAllowed bool,
	opts ToolPolicyOptions,
) (PolicyEvaluation, bool) {
	extraReadOnlyRoots := opts.ExtraReadOnlyRoots
	extraScratchRoots := opts.ExtraScratchRoots
	rawCmd := normalizeExecString(strings.Join(argv, " "))
	gitCwd := cwd
	fsEvalMode := "auto"
	if accessMode == "full" {
		fsEvalMode = "full"
	}
	var deferredAsk *PolicyEvaluation
	recordGitAsk := func(ev PolicyEvaluation) {
		if deferredAsk == nil || (!deferredAsk.sensitiveDaemon && !deferredAsk.explicitRuleAsk && (ev.sensitiveDaemon || ev.explicitRuleAsk)) {
			cp := ev
			deferredAsk = &cp
		}
	}
	// Inspect global git flags before subcommand (`git -C <dir> ...`, `git -c core.sshCommand=...`).
	subIdx := -1
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			break
		}
		if (a == "-C" && i+1 < len(argv)) || (strings.HasPrefix(a, "-C") && len(a) > 2) {
			var dirVal string
			var dirDyn bool
			if a == "-C" {
				dirVal = argv[i+1]
				dirDyn = i+1 < len(dyn) && dyn[i+1]
				i++
			} else {
				dirVal = a[2:]
				dirDyn = i < len(dyn) && dyn[i]
			}
			if dirDyn {
				recordGitAsk(askNonPersistable("exec", rawCmd, "git -C with dynamic directory requires approval", "medium", accessMode, rawCmd))
				continue
			}
			gitCwd = resolvePathForPolicy(gitCwd, expandHomePrefix(dirVal))
			ev := EvaluateFSCheckWithOptions("fs_read", "", gitCwd, dirVal, fsEvalMode, workspace, brainDir, projectReadOnly, rules, opts)
			if ev.Verdict == VerdictDeny {
				return ev, false
			}
			if ev.Verdict == VerdictAsk {
				recordGitAsk(ev)
			}
			gitCwd = filepath.Clean(gitCwd)
			continue
		}
		if (a == "-c" && i+1 < len(argv)) || (strings.HasPrefix(a, "-c") && len(a) > 2) {
			cfgVal := a[2:]
			if a == "-c" {
				cfgVal = argv[i+1]
				i++
			}
			if isDangerousGitConfigKV(cfgVal) {
				recordGitAsk(askNonPersistable("exec", rawCmd, fmt.Sprintf("git -c %s overrides executable git hooks/helpers and requires approval", cfgVal), "high", accessMode, rawCmd))
			}
			continue
		}
		if a == "--config-env" || strings.HasPrefix(a, "--config-env=") {
			if a == "--config-env" && i+1 < len(argv) {
				i++
			}
			recordGitAsk(askNonPersistable("exec", rawCmd, fmt.Sprintf("git %s injects git configuration from environment and requires approval", a), "high", accessMode, rawCmd))
			continue
		}
		if strings.HasPrefix(a, "--exec-path=") || (a == "--exec-path" && i+1 < len(argv)) {
			if a == "--exec-path" && i+1 < len(argv) {
				i++
			}
			recordGitAsk(askNonPersistable("exec", rawCmd, fmt.Sprintf("git %s overrides executable git helper path and requires approval", a), "high", accessMode, rawCmd))
			continue
		}
		if strings.HasPrefix(a, "--git-dir") || strings.HasPrefix(a, "--work-tree") {
			if (a == "--git-dir" || a == "--work-tree") && i+1 < len(argv) {
				i++
			}
			recordGitAsk(askNonPersistable("exec", rawCmd, fmt.Sprintf("git %s targeting custom git directory requires approval", a), "medium", accessMode, rawCmd))
			continue
		}
		if strings.HasPrefix(a, "-") {
			// `git --version` or `git --help`
			if a == "--version" || a == "-v" || a == "--help" || a == "-h" {
				if deferredAsk != nil {
					return *deferredAsk, false
				}
				return PolicyEvaluation{Verdict: VerdictAllow}, explicitExecAllowed
			}
			continue
		}
		subIdx = i
		break
	}
	if subIdx < 0 {
		if deferredAsk != nil {
			return *deferredAsk, false
		}
		return PolicyEvaluation{Verdict: VerdictAllow}, explicitExecAllowed
	}
	sub := strings.ToLower(argv[subIdx])
	subArgs := argv[subIdx+1:]

	// Destructive git operations ALWAYS ask unless explicitly allowed (and never persist!),
	// recorded as deferredAsk so later --output / daemon-write VerdictDeny checks always win.
	switch sub {
	case "reset":
		for _, a := range subArgs {
			if a == "--hard" || a == "--merge" {
				recordGitAsk(askNonPersistable("exec", rawCmd, "Destructive git operation discards uncommitted work", "high", accessMode, rawCmd))
				break
			}
		}
	case "clean":
		for _, a := range subArgs {
			if strings.HasPrefix(a, "-") && !strings.Contains(a, "n") && a != "--dry-run" && strings.ContainsAny(a, "fdxX") {
				recordGitAsk(askNonPersistable("exec", rawCmd, "Destructive git clean deletes untracked files", "high", accessMode, rawCmd))
				break
			}
		}
	case "checkout":
		for _, a := range subArgs {
			if a == "--" || a == "." || a == "-f" || a == "--force" {
				recordGitAsk(askNonPersistable("exec", rawCmd, "Discarding working-tree changes requires approval", "high", accessMode, rawCmd))
				break
			}
		}
	case "restore":
		stagedOnly := false
		for _, a := range subArgs {
			if a == "--staged" || a == "-S" {
				stagedOnly = true
			}
			if a == "--worktree" || a == "-W" {
				stagedOnly = false
			}
		}
		if !stagedOnly {
			recordGitAsk(askNonPersistable("exec", rawCmd, "Discarding working-tree changes requires approval", "high", accessMode, rawCmd))
		}
	case "branch":
		for _, a := range subArgs {
			if a == "-D" || strings.Contains(a, "D") && strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") {
				recordGitAsk(askNonPersistable("exec", rawCmd, "Force-deleting a git branch requires approval", "high", accessMode, rawCmd))
				break
			}
		}
	}

	// Check sensitive daemon path references anywhere in git argv before any allow path.
	// Return early ONLY on VerdictDeny; defer VerdictAsk via recordGitAsk so a later
	// --output daemon-write VerdictDeny always wins under default policy="ask".
	if mention, ok := argvMentionsSensitiveDaemonPath("git", argv[1:], gitCwd, brainDir, extraReadOnlyRoots, extraScratchRoots); ok {
		if ev, block := sensitiveDaemonReadEval(
			opts,
			mention,
			`Command "git" references protected daemon path and requires explicit one-time confirmation`,
			`Command "git" references protected daemon path and is denied by host security settings`,
			accessMode,
			rawCmd,
		); block {
			if ev.Verdict == VerdictDeny {
				return ev, false
			}
			recordGitAsk(ev)
		}
	}

	// Inspect subcommand flags that write arbitrary files (--output) or read/execute outside repo.
	for i := 0; i < len(subArgs); i++ {
		a := subArgs[i]
		if a == "--" {
			break
		}
		if a == "--output" || strings.HasPrefix(a, "--output=") {
			outPath := ""
			if a == "--output" {
				if i+1 < len(subArgs) {
					outPath = subArgs[i+1]
					i++
				}
			} else {
				outPath = strings.TrimPrefix(a, "--output=")
			}
			if outPath != "" && outPath != "-" && !isNullTarget(outPath) {
				resolved := resolvePathForPolicy(gitCwd, expandHomePrefix(outPath))
				ev := EvaluateFSCheckWithOptions("fs_write", "", resolved, outPath, fsEvalMode, workspace, brainDir, projectReadOnly, rules, opts)
				if ev.Verdict == VerdictDeny {
					return ev, false
				}
				if ev.Verdict == VerdictAsk {
					recordGitAsk(ev)
				}
			}
			continue
		}
		if a == "--ext-diff" && accessMode != "full" {
			recordGitAsk(askNonPersistable("exec", rawCmd, fmt.Sprintf("git %s --ext-diff invokes external diff helpers and requires approval", sub), "high", accessMode, rawCmd))
		}
		if a == "--no-index" && (sub == "diff" || sub == "grep") && accessMode != "full" {
			recordGitAsk(askNonPersistable("fs_read", rawCmd, fmt.Sprintf("git %s --no-index reads arbitrary paths outside the git repository and requires approval", sub), "medium", accessMode, rawCmd))
		}
		if sub == "config" {
			if a == "-f" || (strings.HasPrefix(a, "-f") && len(a) > 2) || a == "--file" || strings.HasPrefix(a, "--file=") {
				cfgPath := ""
				switch {
				case a == "-f" || a == "--file":
					if i+1 < len(subArgs) {
						cfgPath = subArgs[i+1]
						i++
					}
				case strings.HasPrefix(a, "-f"):
					cfgPath = a[2:]
				default:
					cfgPath = strings.TrimPrefix(a, "--file=")
				}
				if cfgPath != "" && cfgPath != "-" && !isNullTarget(cfgPath) {
					resolved := resolvePathForPolicy(gitCwd, expandHomePrefix(cfgPath))
					ev := EvaluateFSCheckWithOptions("fs_read", "", resolved, cfgPath, fsEvalMode, workspace, brainDir, projectReadOnly, rules, opts)
					if ev.Verdict == VerdictDeny {
						return ev, false
					}
					if ev.Verdict == VerdictAsk {
						recordGitAsk(ev)
					}
				}
				continue
			}
			if (a == "--global" || a == "--system") && accessMode != "full" {
				recordGitAsk(askNonPersistable("fs_read", rawCmd, fmt.Sprintf("git config %s accesses host configuration outside the workspace and requires approval", a), "medium", accessMode, rawCmd))
			}
		}
	}
	if deferredAsk != nil {
		return *deferredAsk, false
	}

	if explicitExecAllowed {
		return PolicyEvaluation{
			Verdict: VerdictAllow,
			Meta: ToolApprovalMeta{
				CallGrants: []PermissionRule{{Effect: "allow", Kind: "exec", Pattern: rawCmd}},
			},
		}, true
	}

	// Read-only git subcommands:
	isReadOnlyGit := false
	switch sub {
	case "status", "diff", "log", "show", "rev-parse", "ls-files", "ls-tree", "cat-file",
		"blame", "shortlog", "describe", "name-rev", "for-each-ref", "grep", "reflog", "merge-base":
		isReadOnlyGit = true
	case "branch":
		isReadOnlyGit = len(subArgs) == 0 || allFlagsIn(subArgs, "-a", "--all", "-r", "--remotes", "-l", "--list", "-v", "-vv", "--show-current", "--contains", "--merged", "--no-merged")
	case "tag":
		isReadOnlyGit = len(subArgs) == 0 || (len(subArgs) >= 1 && (subArgs[0] == "-l" || subArgs[0] == "--list"))
	case "remote":
		isReadOnlyGit = len(subArgs) == 0 || (len(subArgs) == 1 && subArgs[0] == "-v") || (len(subArgs) == 2 && subArgs[0] == "get-url")
	case "stash":
		isReadOnlyGit = len(subArgs) >= 1 && (subArgs[0] == "list" || subArgs[0] == "show")
	case "apply":
		for _, a := range subArgs {
			if a == "--check" {
				isReadOnlyGit = true
			}
		}
	case "config":
		for _, a := range subArgs {
			if a == "--get" || a == "--get-all" || a == "--list" || a == "-l" {
				isReadOnlyGit = true
			}
		}
	}
	if isReadOnlyGit {
		return PolicyEvaluation{
			Verdict: VerdictAllow,
			Meta: ToolApprovalMeta{
				CallGrants: []PermissionRule{{Effect: "allow", Kind: "exec", Pattern: rawCmd}},
			},
		}, false
	}

	// Workspace-local non-destructive git subcommands (allowed in auto when !projectReadOnly):
	if !projectReadOnly {
		switch sub {
		case "add", "commit", "mv", "rm":
			return PolicyEvaluation{
				Verdict: VerdictAllow,
				Meta: ToolApprovalMeta{
					CallGrants: []PermissionRule{{Effect: "allow", Kind: "exec", Pattern: rawCmd}},
				},
			}, false
		case "stash":
			if len(subArgs) == 0 || subArgs[0] == "push" || subArgs[0] == "save" || subArgs[0] == "apply" || subArgs[0] == "pop" {
				return PolicyEvaluation{
					Verdict: VerdictAllow,
					Meta: ToolApprovalMeta{
						CallGrants: []PermissionRule{{Effect: "allow", Kind: "exec", Pattern: rawCmd}},
					},
				}, false
			}
		case "switch":
			return PolicyEvaluation{
				Verdict: VerdictAllow,
				Meta: ToolApprovalMeta{
					CallGrants: []PermissionRule{{Effect: "allow", Kind: "exec", Pattern: rawCmd}},
				},
			}, false
		case "checkout":
			if len(subArgs) == 2 && (subArgs[0] == "-b" || subArgs[0] == "-B") {
				return PolicyEvaluation{
					Verdict: VerdictAllow,
					Meta: ToolApprovalMeta{
						CallGrants: []PermissionRule{{Effect: "allow", Kind: "exec", Pattern: rawCmd}},
					},
				}, false
			}
		}
	}

	// Remote / mutating git subcommands (`git push`, `git pull`, `git fetch`, `git rebase`, etc.) prompt!
	prop, ok := ProposeExecRule([]string{"git", sub})
	risk := "medium"
	reason := fmt.Sprintf("git %s modifies repository state or communicates with remotes", sub)
	if sub == "push" {
		reason = "Pushing commits to a remote repository requires approval"
	}
	return PolicyEvaluation{
		Verdict: VerdictAsk,
		Meta: ToolApprovalMeta{
			Capability:      "exec",
			Target:          rawCmd,
			Reason:          reason,
			Risk:            risk,
			AccessMode:      accessMode,
			ProposedRule:    prop,
			CanAllowSession: ok,
			CanAllowAlways:  ok,
			CallGrants:      []PermissionRule{{Effect: "allow", Kind: "exec", Pattern: rawCmd}},
		},
	}, false
}

func isDangerousGitConfigKV(kv string) bool {
	cfgKV := strings.ToLower(strings.TrimSpace(kv))
	for _, needle := range []string{
		"sshcommand", "fsmonitor", "hookspath", "pager", "credential",
		"proxy", "alias.", "diff.external", "core.editor", "sequence.editor",
		"askpass", "textconv", "filter.", "uploadpack", "receivepack",
		"include.", "includeif.", ".command", ".driver", "gpg.", ".cmd", "cookiefile",
	} {
		if strings.Contains(cfgKV, needle) {
			return true
		}
	}
	return false
}

func allFlagsIn(args []string, allowed ...string) bool {
	set := make(map[string]bool, len(allowed))
	for _, a := range allowed {
		set[a] = true
	}
	for _, a := range args {
		if !set[a] {
			return false
		}
	}
	return true
}

func evalCurlWgetCommand(
	bin string,
	argv []string,
	dyn []bool,
	cwd, workspace, brainDir, accessMode string,
	projectReadOnly bool,
	rules []PermissionRule,
	explicitExecAllowed bool,
	opts ToolPolicyOptions,
) (PolicyEvaluation, bool) {
	rawCmd := normalizeExecString(strings.Join(argv, " "))
	var urls []string
	var outFiles []string
	var inFiles []string
	curlRemoteName := false
	hasIndirectConfig := false
	wgetSpider := false

	addDataFile := func(val string, urlencode bool) {
		if fp := extractCurlDataFile(val, urlencode); fp != "" {
			inFiles = append(inFiles, fp)
		}
	}
	addFormFile := func(val string) {
		if fp := extractCurlFormFile(val); fp != "" {
			inFiles = append(inFiles, fp)
		}
	}

	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			urls = append(urls, argv[i+1:]...)
			break
		}
		// Long flags with attached `=` or separate argument.
		switch {
		case a == "--output" && i+1 < len(argv):
			outFiles = append(outFiles, argv[i+1])
			i++
			continue
		case strings.HasPrefix(a, "--output="):
			outFiles = append(outFiles, strings.TrimPrefix(a, "--output="))
			continue
		case a == "--output-document" && i+1 < len(argv):
			outFiles = append(outFiles, argv[i+1])
			i++
			continue
		case strings.HasPrefix(a, "--output-document="):
			outFiles = append(outFiles, strings.TrimPrefix(a, "--output-document="))
			continue
		case a == "--remote-name" || a == "--remote-name-all":
			curlRemoteName = true
			continue
		case a == "--upload-file" && i+1 < len(argv):
			inFiles = append(inFiles, argv[i+1])
			i++
			continue
		case strings.HasPrefix(a, "--upload-file="):
			inFiles = append(inFiles, strings.TrimPrefix(a, "--upload-file="))
			continue
		case (a == "--data" || a == "--data-binary" || a == "--data-ascii") && i+1 < len(argv):
			addDataFile(argv[i+1], false)
			i++
			continue
		case strings.HasPrefix(a, "--data="):
			addDataFile(strings.TrimPrefix(a, "--data="), false)
			continue
		case strings.HasPrefix(a, "--data-binary="):
			addDataFile(strings.TrimPrefix(a, "--data-binary="), false)
			continue
		case strings.HasPrefix(a, "--data-ascii="):
			addDataFile(strings.TrimPrefix(a, "--data-ascii="), false)
			continue
		case a == "--data-urlencode" && i+1 < len(argv):
			addDataFile(argv[i+1], true)
			i++
			continue
		case strings.HasPrefix(a, "--data-urlencode="):
			addDataFile(strings.TrimPrefix(a, "--data-urlencode="), true)
			continue
		case a == "--form" && i+1 < len(argv):
			addFormFile(argv[i+1])
			i++
			continue
		case strings.HasPrefix(a, "--form="):
			addFormFile(strings.TrimPrefix(a, "--form="))
			continue
		case a == "--post-file" && i+1 < len(argv):
			inFiles = append(inFiles, argv[i+1])
			i++
			continue
		case strings.HasPrefix(a, "--post-file="):
			inFiles = append(inFiles, strings.TrimPrefix(a, "--post-file="))
			continue
		case a == "--config" && i+1 < len(argv):
			inFiles = append(inFiles, argv[i+1])
			hasIndirectConfig = true
			i++
			continue
		case strings.HasPrefix(a, "--config="):
			inFiles = append(inFiles, strings.TrimPrefix(a, "--config="))
			hasIndirectConfig = true
			continue
		case bin == "wget" && a == "--input-file" && i+1 < len(argv):
			inFiles = append(inFiles, argv[i+1])
			hasIndirectConfig = true
			i++
			continue
		case bin == "wget" && strings.HasPrefix(a, "--input-file="):
			inFiles = append(inFiles, strings.TrimPrefix(a, "--input-file="))
			hasIndirectConfig = true
			continue
		case bin == "wget" && a == "--spider":
			wgetSpider = true
			continue
		case bin == "curl" && (a == "--cookie-jar" || a == "--dump-header" || a == "--output-dir") && i+1 < len(argv):
			outFiles = append(outFiles, argv[i+1])
			i++
			continue
		case bin == "curl" && strings.HasPrefix(a, "--cookie-jar="):
			outFiles = append(outFiles, strings.TrimPrefix(a, "--cookie-jar="))
			continue
		case bin == "curl" && strings.HasPrefix(a, "--dump-header="):
			outFiles = append(outFiles, strings.TrimPrefix(a, "--dump-header="))
			continue
		case bin == "curl" && strings.HasPrefix(a, "--output-dir="):
			outFiles = append(outFiles, strings.TrimPrefix(a, "--output-dir="))
			continue
		case (a == "--proxy" || a == "--preproxy" || a == "--socks4" || a == "--socks4a" || a == "--socks5" || a == "--socks5-hostname") && i+1 < len(argv):
			urls = append(urls, argv[i+1])
			i++
			continue
		case strings.HasPrefix(a, "--proxy="):
			urls = append(urls, strings.TrimPrefix(a, "--proxy="))
			continue
		case strings.HasPrefix(a, "--preproxy="):
			urls = append(urls, strings.TrimPrefix(a, "--preproxy="))
			continue
		case strings.HasPrefix(a, "--socks4="):
			urls = append(urls, strings.TrimPrefix(a, "--socks4="))
			continue
		case strings.HasPrefix(a, "--socks4a="):
			urls = append(urls, strings.TrimPrefix(a, "--socks4a="))
			continue
		case strings.HasPrefix(a, "--socks5="):
			urls = append(urls, strings.TrimPrefix(a, "--socks5="))
			continue
		case strings.HasPrefix(a, "--socks5-hostname="):
			urls = append(urls, strings.TrimPrefix(a, "--socks5-hostname="))
			continue
		case a == "--url" && i+1 < len(argv):
			urls = append(urls, argv[i+1])
			i++
			continue
		case strings.HasPrefix(a, "--url="):
			urls = append(urls, strings.TrimPrefix(a, "--url="))
			continue
		case (a == "--resolve" || a == "--connect-to") && i+1 < len(argv):
			urls = append(urls, extractCurlOverrideTargets(a, argv[i+1])...)
			i++
			continue
		case strings.HasPrefix(a, "--resolve="):
			urls = append(urls, extractCurlOverrideTargets("--resolve", strings.TrimPrefix(a, "--resolve="))...)
			continue
		case strings.HasPrefix(a, "--connect-to="):
			urls = append(urls, extractCurlOverrideTargets("--connect-to", strings.TrimPrefix(a, "--connect-to="))...)
			continue
		}

		// Short flags (including attached values `-oFILE`, `-OFILE`, `-TFILE`,
		// `-d@FILE`, `-Ffile=@FILE`, `-xPROXY`, and clustered flags `-qOFILE`, `-fsSLoFILE`).
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) >= 2 {
			consumed := false
			flags := a[1:]
			for j := 0; j < len(flags); j++ {
				ch := flags[j]
				rest := flags[j+1:]
				takeVal := func() (string, bool) {
					if rest != "" {
						return rest, true
					}
					if i+1 < len(argv) {
						i++
						return argv[i], true
					}
					return "", false
				}
				switch ch {
				case 'o':
					if v, ok := takeVal(); ok {
						outFiles = append(outFiles, v)
					}
					consumed = true
				case 'O':
					if bin == "wget" {
						if v, ok := takeVal(); ok {
							outFiles = append(outFiles, v)
						}
						consumed = true
					} else {
						curlRemoteName = true
					}
				case 'T':
					if bin == "curl" {
						if v, ok := takeVal(); ok {
							inFiles = append(inFiles, v)
						}
						consumed = true
					} else {
						_, _ = takeVal()
						consumed = true
					}
				case 'd':
					if bin == "curl" {
						if v, ok := takeVal(); ok {
							addDataFile(v, false)
						}
						consumed = true
					}
				case 'F':
					if bin == "curl" {
						if v, ok := takeVal(); ok {
							addFormFile(v)
						}
						consumed = true
					}
				case 'K':
					if bin == "curl" {
						if v, ok := takeVal(); ok {
							inFiles = append(inFiles, v)
						}
						hasIndirectConfig = true
						consumed = true
					}
				case 'i':
					if bin == "wget" {
						if v, ok := takeVal(); ok {
							inFiles = append(inFiles, v)
						}
						hasIndirectConfig = true
						consumed = true
					}
				case 'c', 'D':
					if bin == "curl" {
						if v, ok := takeVal(); ok {
							outFiles = append(outFiles, v)
						}
						consumed = true
					}
				case 'x':
					if v, ok := takeVal(); ok {
						urls = append(urls, v)
					}
					consumed = true
				case 'X', 'H', 'u', 'A', 'e', 'm', 'b', 'w':
					if bin == "curl" {
						_, _ = takeVal()
						consumed = true
					}
				case 't', 'U', 'P':
					if bin == "wget" {
						_, _ = takeVal()
						consumed = true
					}
				}
				if consumed {
					break
				}
			}
			continue
		}

		if isCurlWgetValueFlag(bin, a) && i+1 < len(argv) {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		if looksLikeCurlWgetURLArg(a) {
			urls = append(urls, a)
		}
	}

	if projectReadOnly && (curlRemoteName || hasIndirectConfig || (bin == "wget" && !wgetSpider && len(outFiles) == 0)) {
		return PolicyEvaluation{
			Verdict: VerdictDeny,
			Meta: ToolApprovalMeta{
				Capability: "fs_write",
				Target:     rawCmd,
				Reason:     "Read-only mode: downloading files into workspace is not allowed",
			},
		}, false
	}

	fsEvalMode := "auto"
	if accessMode == "full" {
		fsEvalMode = "full"
	}
	var deferredAsk *PolicyEvaluation
	recordCurlAsk := func(ev PolicyEvaluation) {
		if deferredAsk == nil || (!deferredAsk.sensitiveDaemon && !deferredAsk.explicitRuleAsk && (ev.sensitiveDaemon || ev.explicitRuleAsk)) {
			cp := ev
			deferredAsk = &cp
		}
	}
	for _, out := range outFiles {
		if isNullTarget(out) || out == "-" {
			continue
		}
		resolved := resolvePathForPolicy(cwd, expandHomePrefix(out))
		ev := EvaluateFSCheckWithOptions("fs_write", "", resolved, out, fsEvalMode, workspace, brainDir, projectReadOnly, rules, opts)
		if ev.Verdict == VerdictDeny {
			return ev, false
		}
		if ev.Verdict == VerdictAsk {
			recordCurlAsk(ev)
		}
	}
	for _, inF := range inFiles {
		if inF == "" || inF == "-" || isNullTarget(inF) {
			continue
		}
		resolved := resolvePathForPolicy(cwd, expandHomePrefix(inF))
		ev := EvaluateFSCheckWithOptions("fs_read", "", resolved, inF, fsEvalMode, workspace, brainDir, projectReadOnly, rules, opts)
		if ev.Verdict == VerdictDeny {
			return ev, false
		}
		if ev.Verdict == VerdictAsk {
			recordCurlAsk(ev)
		}
	}
	if hasIndirectConfig && accessMode != "full" {
		recordCurlAsk(askNonPersistable("net", rawCmd, fmt.Sprintf("%s config/input file may hide URLs or output targets and requires approval", bin), "high", accessMode, rawCmd))
	}

	if len(urls) == 0 {
		if deferredAsk != nil {
			return *deferredAsk, false
		}
		if accessMode == "full" || explicitExecAllowed {
			return PolicyEvaluation{Verdict: VerdictAllow}, true
		}
		prop, ok := ProposeExecRule(argv)
		return PolicyEvaluation{
			Verdict: VerdictAsk,
			Meta: ToolApprovalMeta{
				Capability:      "net",
				Target:          rawCmd,
				Reason:          "Outbound network command requires approval",
				Risk:            "medium",
				AccessMode:      accessMode,
				ProposedRule:    prop,
				CanAllowSession: ok,
				CanAllowAlways:  ok,
				CallGrants:      []PermissionRule{{Effect: "allow", Kind: "exec", Pattern: rawCmd}},
			},
		}, false
	}

	var callGrants []PermissionRule
	callGrants = append(callGrants, PermissionRule{Effect: "allow", Kind: "exec", Pattern: rawCmd})
	allExplicit := explicitExecAllowed
	for _, rawU := range urls {
		candidate := strings.TrimSpace(rawU)
		if candidate == "" {
			continue
		}
		if localPath, remoteHost, isFile := parseFileURLArg(candidate); isFile {
			if remoteHost != "" {
				if isCloudMetadataHost(remoteHost) {
					return PolicyEvaluation{
						Verdict: VerdictDeny,
						Meta: ToolApprovalMeta{
							Capability: "net",
							Target:     remoteHost,
							Reason:     fmt.Sprintf("Cloud metadata endpoint %q is blocked", remoteHost),
						},
					}, false
				}
				return PolicyEvaluation{
					Verdict: VerdictDeny,
					Meta: ToolApprovalMeta{
						Capability: "fs_read",
						Target:     candidate,
						Reason:     fmt.Sprintf("Remote file URL %q is not allowed", candidate),
					},
				}, false
			}
			if localPath == "" {
				return PolicyEvaluation{
					Verdict: VerdictDeny,
					Meta: ToolApprovalMeta{
						Capability: "fs_read",
						Target:     candidate,
						Reason:     fmt.Sprintf("Invalid file URL %q is not allowed", candidate),
					},
				}, false
			}
			resolved := resolvePathForPolicy(cwd, expandHomePrefix(localPath))
			ev := EvaluateFSCheckWithOptions("fs_read", "", resolved, candidate, fsEvalMode, workspace, brainDir, projectReadOnly, rules, opts)
			if ev.Verdict == VerdictDeny {
				ev.Meta.AccessMode = accessMode
				return ev, false
			}
			if ev.Verdict == VerdictAsk {
				ev.Meta.AccessMode = accessMode
				recordCurlAsk(ev)
			}
			continue
		}
		if !strings.Contains(candidate, "://") {
			candidate = "http://" + candidate
		}
		u, err := url.Parse(candidate)
		if err != nil || u.Hostname() == "" {
			allExplicit = false
			continue
		}
		rawHost := u.Hostname()
		host := normalizeHostForSSRF(rawHost)
		port := urlEffectivePort(u)

		// 1. Cloud metadata endpoints are ALWAYS hard-blocked in every mode (including "full" and explicitExecAllowed).
		if isCloudMetadataHost(rawHost) {
			return PolicyEvaluation{
				Verdict: VerdictDeny,
				Meta: ToolApprovalMeta{
					Capability: "net",
					Target:     nonEmpty(u.Host, rawHost),
					Reason:     fmt.Sprintf("Cloud metadata endpoint %q is blocked", rawHost),
				},
			}, false
		}

		// 1b. Blocked loopback ports (daemon admin IPC / runner control ports) are ALWAYS hard-blocked.
		if isLoopbackOrUnspecifiedHostForPortBlock(rawHost) && port != "" && len(opts.BlockedLoopbackPorts) > 0 {
			for _, bp := range opts.BlockedLoopbackPorts {
				if bp > 0 && fmt.Sprintf("%d", bp) == port {
					return PolicyEvaluation{
						Verdict: VerdictDeny,
						Meta: ToolApprovalMeta{
							Capability: "net",
							Target:     nonEmpty(u.Host, rawHost),
							Reason:     fmt.Sprintf("Loopback port %d is blocked for security", bp),
						},
					}, false
				}
			}
		}

		// 2. Explicit Deny / Ask rules on net.
		if eff, r := matchNetRulesHostPort(rules, rawHost, port, workspace); eff == "deny" {
			return PolicyEvaluation{
				Verdict: VerdictDeny,
				Meta: ToolApprovalMeta{
					Capability: "net",
					Target:     u.Host,
					Reason:     fmt.Sprintf("Network access to %q blocked by rule %q", u.Host, r.Pattern),
				},
			}, false
		} else if eff == "ask" {
			callGrants = append(callGrants, PermissionRule{Effect: "allow", Kind: "net", Pattern: host})
			ev := askNonPersistable("net", nonEmpty(u.Host, host), fmt.Sprintf("Network access to %q requires approval by rule %q", nonEmpty(u.Host, host), r.Pattern), "medium", accessMode, rawCmd)
			ev.explicitRuleAsk = true
			ev.Meta.CallGrants = append([]PermissionRule(nil), callGrants...)
			recordCurlAsk(ev)
			continue
		}

		// 3. In jailed modes ("auto" and "ask"), hard-deny *.localhost subdomains,
		// non-canonical IP encodings (127.1, integer/hex/octal IPs), and non-loopback
		// private/reserved IPs — matching fetch_url & QuickJS fetch SSRF parity.
		if accessMode != "full" {
			if strings.HasSuffix(host, ".localhost") {
				return PolicyEvaluation{
					Verdict: VerdictDeny,
					Meta: ToolApprovalMeta{
						Capability: "net",
						Target:     nonEmpty(u.Host, rawHost),
						Reason:     fmt.Sprintf("Localhost subdomain %q is blocked for security", rawHost),
					},
				}, false
			}
			if addr, nonCanonical, ok := parseNormalizedAddrWithKind(rawHost); ok {
				if nonCanonical {
					return PolicyEvaluation{
						Verdict: VerdictDeny,
						Meta: ToolApprovalMeta{
							Capability: "net",
							Target:     nonEmpty(u.Host, rawHost),
							Reason:     fmt.Sprintf("Non-canonical IP address encoding %q is blocked", rawHost),
						},
					}, false
				}
				if !addr.IsLoopback() && isPrivateOrReservedAddr(addr) {
					return PolicyEvaluation{
						Verdict: VerdictDeny,
						Meta: ToolApprovalMeta{
							Capability: "net",
							Target:     nonEmpty(u.Host, rawHost),
							Reason:     fmt.Sprintf("Private or reserved IP address %q is blocked", rawHost),
						},
					}, false
				}
			}
		}

		// 4. Explicit Allow rules on net.
		if eff, _ := matchNetRulesHostPort(rules, rawHost, port, workspace); eff == "allow" {
			callGrants = append(callGrants, PermissionRule{Effect: "allow", Kind: "net", Pattern: host})
			continue
		}

		if accessMode == "full" {
			continue
		}
		if isLoopbackHost(rawHost) && accessMode == "auto" {
			continue
		}
		if explicitExecAllowed {
			callGrants = append(callGrants, PermissionRule{Effect: "allow", Kind: "net", Pattern: host})
			continue
		}
		prop, ok := ProposeNetRule(rawHost)
		callGrants = append(callGrants, PermissionRule{Effect: "allow", Kind: "net", Pattern: host})
		recordCurlAsk(PolicyEvaluation{
			Verdict: VerdictAsk,
			Meta: ToolApprovalMeta{
				Capability:      "net",
				Target:          host,
				Reason:          fmt.Sprintf("Outbound network request via %s requires approval", bin),
				Risk:            "medium",
				AccessMode:      accessMode,
				ProposedRule:    prop,
				CanAllowSession: ok,
				CanAllowAlways:  ok,
				CallGrants:      append([]PermissionRule(nil), callGrants...),
			},
		})
	}
	if deferredAsk != nil {
		return *deferredAsk, false
	}
	return PolicyEvaluation{
		Verdict: VerdictAllow,
		Meta:    ToolApprovalMeta{CallGrants: callGrants},
	}, allExplicit
}

func extractCurlDataFile(val string, urlencode bool) string {
	s := strings.TrimSpace(val)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "@") {
		fp := strings.TrimSpace(s[1:])
		if fp != "" && fp != "-" {
			return fp
		}
		return ""
	}
	if urlencode {
		if idx := strings.IndexByte(s, '@'); idx >= 0 {
			fp := strings.TrimSpace(s[idx+1:])
			if fp != "" && fp != "-" {
				return fp
			}
		}
	}
	return ""
}

func extractCurlFormFile(val string) string {
	s := strings.TrimSpace(val)
	if s == "" {
		return ""
	}
	rhs := s
	if eq := strings.IndexByte(s, '='); eq >= 0 {
		rhs = s[eq+1:]
	}
	rhs = strings.TrimSpace(rhs)
	if !strings.HasPrefix(rhs, "@") && !strings.HasPrefix(rhs, "<") {
		return ""
	}
	fp := rhs[1:]
	if semi := strings.IndexByte(fp, ';'); semi >= 0 {
		fp = fp[:semi]
	}
	fp = strings.Trim(strings.TrimSpace(fp), `"'`)
	if fp == "" || fp == "-" {
		return ""
	}
	return fp
}

func isCurlWgetValueFlag(bin, flag string) bool {
	switch flag {
	case "-X", "--request", "-H", "--header", "-d", "--data", "--data-raw",
		"--data-binary", "--data-urlencode", "-F", "--form", "-u", "--user",
		"-A", "--user-agent", "-e", "--referer", "-m", "--max-time",
		"--connect-timeout", "--retry", "-b", "--cookie", "-c", "--cookie-jar",
		"-x", "--proxy", "--resolve", "--connect-to", "-w", "--write-out":
		return true
	}
	if bin == "wget" {
		switch flag {
		case "-t", "--tries", "-T", "--timeout", "-U", "-P", "--directory-prefix",
			"--post-data", "--post-file", "--method", "--body-data":
			return true
		}
	}
	return false
}

func looksLikeCurlWgetURLArg(a string) bool {
	s := strings.TrimSpace(a)
	if s == "" || strings.HasPrefix(s, "/") {
		return false
	}
	if strings.Contains(s, "://") || strings.Contains(s, ".") || strings.Contains(s, ":") {
		return true
	}
	hostPart := s
	if slash := strings.IndexByte(hostPart, '/'); slash >= 0 {
		hostPart = hostPart[:slash]
	}
	if strings.EqualFold(hostPart, "localhost") || strings.EqualFold(hostPart, "metadata") || strings.EqualFold(hostPart, "instance-data") {
		return true
	}
	_, ok := parseInetAtonIPv4(hostPart)
	return ok
}

func splitColonBracketAware(s string) []string {
	var parts []string
	start := 0
	inBracket := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			inBracket = true
		case ']':
			inBracket = false
		case ':':
			if !inBracket {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func extractCurlOverrideTargets(flag, val string) []string {
	v := strings.TrimSpace(strings.TrimPrefix(val, "+"))
	if v == "" {
		return nil
	}
	var out []string
	if flag == "--resolve" {
		// Format: [+]host:port:addr[,addr]...
		parts := splitColonBracketAware(v)
		if len(parts) >= 3 {
			addrs := strings.Join(parts[2:], ":")
			for _, addr := range strings.Split(addrs, ",") {
				addr = strings.TrimSpace(addr)
				if addr != "" {
					if strings.Contains(addr, ":") && !strings.HasPrefix(addr, "[") {
						addr = "[" + addr + "]"
					}
					out = append(out, "http://"+addr)
				}
			}
		}
	} else if flag == "--connect-to" {
		// Format: HOST1:PORT1:HOST2:PORT2 (where HOST may be bracketed IPv6 or empty)
		parts := splitColonBracketAware(v)
		if len(parts) >= 4 {
			host2 := strings.TrimSpace(parts[2])
			port2 := strings.TrimSpace(parts[3])
			if host2 != "" {
				if port2 != "" {
					out = append(out, "http://"+host2+":"+port2)
				} else {
					out = append(out, "http://"+host2)
				}
			}
		}
	}
	return out
}

func argvCloudMetadataTarget(bin string, argv []string) string {
	switch bin {
	case "nc", "ncat", "netcat", "socat", "telnet", "ssh", "scp", "sftp", "ftp":
	default:
		return ""
	}
	for _, arg := range argv[1:] {
		s := strings.TrimSpace(arg)
		if s == "" || strings.HasPrefix(s, "-") {
			continue
		}
		if strings.Contains(s, "://") {
			if u, err := url.Parse(s); err == nil && u.Hostname() != "" && isCloudMetadataHost(u.Hostname()) {
				return u.Hostname()
			}
		}
		cand := s
		if at := strings.LastIndexByte(cand, '@'); at >= 0 {
			cand = cand[at+1:]
		}
		if slash := strings.IndexByte(cand, '/'); slash >= 0 {
			cand = cand[:slash]
		}
		h, _ := splitHostPortLoose(cand)
		if h != "" && isCloudMetadataHost(h) {
			return h
		}
		if isCloudMetadataHost(cand) {
			return cand
		}
	}
	return ""
}

func allKillTargetsAreShellJobs(args []string) bool {
	sawJob := false
	for _, a := range args {
		if a == "-l" {
			return true
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		if strings.HasPrefix(a, "%") {
			sawJob = true
			continue
		}
		return false
	}
	return sawJob
}

func isStandardSystemBinaryPath(p string) bool {
	sl := strings.ToLower(filepath.ToSlash(normalizePlatformPath(p)))
	for _, prefix := range []string{"/bin/", "/usr/bin/", "/usr/local/bin/", "/sbin/", "/usr/sbin/", "/opt/homebrew/bin/", "c:/windows/"} {
		if strings.HasPrefix(sl, prefix) {
			return true
		}
	}
	return false
}

func isAllowedReadOnlyWriteTarget(raw, resolved, brainDir string, extraScratchRoots []string) bool {
	if hasGlobTailTraversal(raw) || hasGlobTailTraversal(resolved) {
		return false
	}
	if len(extraScratchRoots) > 0 {
		inLex := isLexicallyUnderRoots(resolved, extraScratchRoots...)
		inCanon := isAllowedInRoots(resolved, extraScratchRoots...)
		if inLex && !inCanon {
			return false
		}
		if inCanon && inLex {
			return true
		}
	}
	return brainDir != "" && isAllowedInRoots(resolved, brainDir)
}

func checkReadOnlyArgvViolation(bin string, argv []string, dyn []bool, cwd, workspace, brainDir string, extraScratchRoots []string) string {
	switch bin {
	case "rm", "rmdir", "del", "shred", "mkdir", "touch", "mv", "ln", "truncate", "install", "patch":
		// Allowed ONLY if every destination target is explicitly inside brainDir or extraScratchRoots!
		paths := nonFlagArgs(argv[1:])
		if len(paths) == 0 {
			return fmt.Sprintf("Read-only mode: %s is not allowed in workspace", bin)
		}
		for _, p := range paths {
			resolved := resolvePathForPolicy(cwd, expandHomePrefix(p))
			if !isAllowedReadOnlyWriteTarget(p, resolved, brainDir, extraScratchRoots) {
				return fmt.Sprintf("Read-only mode: %s cannot modify workspace path %q", bin, p)
			}
		}
	case "cp":
		paths := nonFlagArgs(argv[1:])
		if len(paths) >= 2 {
			rawDst := paths[len(paths)-1]
			dst := resolvePathForPolicy(cwd, expandHomePrefix(rawDst))
			if !isAllowedReadOnlyWriteTarget(rawDst, dst, brainDir, extraScratchRoots) {
				return fmt.Sprintf("Read-only mode: cp cannot write to workspace path %q", rawDst)
			}
		}
	case "tee":
		for _, p := range nonFlagArgs(argv[1:]) {
			if isNullTarget(p) {
				continue
			}
			resolved := resolvePathForPolicy(cwd, expandHomePrefix(p))
			if !isAllowedReadOnlyWriteTarget(p, resolved, brainDir, extraScratchRoots) {
				return fmt.Sprintf("Read-only mode: tee cannot write to workspace path %q", p)
			}
		}
	case "tar":
		if reason := checkReadOnlyTarViolation(argv[1:], cwd, brainDir, extraScratchRoots); reason != "" {
			return reason
		}
	case "unzip":
		if reason := checkReadOnlyUnzipViolation(argv[1:], cwd, brainDir, extraScratchRoots); reason != "" {
			return reason
		}
	case "chmod", "chown", "chgrp", "dd", "gunzip", "bunzip2", "xz", "rsync":
		return fmt.Sprintf("Read-only mode: %s cannot modify workspace files", bin)
	case "sed":
		for _, a := range argv[1:] {
			if a == "-i" || strings.HasPrefix(a, "-i") || a == "--in-place" || strings.HasPrefix(a, "--in-place=") {
				return "Read-only mode: sed -i in-place file editing is not allowed"
			}
		}
	case "gofmt":
		for _, a := range argv[1:] {
			if a == "-w" {
				return "Read-only mode: gofmt -w is not allowed"
			}
		}
	case "git":
		sub, rest := extractCLISubcommand("git", argv[1:])
		switch strings.ToLower(sub) {
		case "add", "commit", "rm", "mv", "clean", "reset", "checkout", "restore",
			"init", "clone", "pull", "merge", "rebase", "cherry-pick", "am", "revert", "switch":
			return fmt.Sprintf("Read-only mode: git %s modifies workspace files", sub)
		case "stash":
			if len(rest) == 0 || (rest[0] != "list" && rest[0] != "show") {
				return "Read-only mode: git stash modifies workspace files"
			}
		case "apply":
			if !hasAnyFlag(rest, "--check") {
				return "Read-only mode: git apply modifies workspace files"
			}
		}
		for i := 0; i < len(rest); i++ {
			a := rest[i]
			if a == "--" {
				break
			}
			if a == "--output" || strings.HasPrefix(a, "--output=") {
				outPath := ""
				if a == "--output" {
					if i+1 < len(rest) {
						outPath = rest[i+1]
						i++
					}
				} else {
					outPath = strings.TrimPrefix(a, "--output=")
				}
				if outPath == "-" || isNullTarget(outPath) {
					continue
				}
				if outPath == "" {
					return fmt.Sprintf("Read-only mode: git %s --output modifies files", sub)
				}
				resolved := resolvePathForPolicy(cwd, expandHomePrefix(outPath))
				if !isAllowedReadOnlyWriteTarget(outPath, resolved, brainDir, extraScratchRoots) {
					return fmt.Sprintf("Read-only mode: git %s --output=%q cannot write outside allowed scratch", sub, outPath)
				}
			}
		}
	case "go":
		sub, _ := extractCLISubcommand("go", argv[1:])
		switch sub {
		case "fmt", "generate", "get", "install":
			return fmt.Sprintf("Read-only mode: go %s modifies workspace files", sub)
		case "mod":
			if len(argv) >= 3 && (argv[2] == "tidy" || argv[2] == "init" || argv[2] == "edit" || argv[2] == "vendor") {
				return fmt.Sprintf("Read-only mode: go mod %s modifies workspace files", argv[2])
			}
		}
	case "npm", "pnpm", "yarn", "bun":
		sub, _ := extractCLISubcommand(bin, argv[1:])
		switch sub {
		case "install", "i", "add", "remove", "uninstall", "update", "up", "init", "create", "link", "publish":
			return fmt.Sprintf("Read-only mode: %s %s modifies files", bin, sub)
		}
	}
	return ""
}

func checkReadOnlyUnzipViolation(args []string, cwd, brainDir string, extraScratchRoots []string) string {
	rawTargetDir := "."
	targetDir := resolvePath(cwd, ".")
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if a == "-l" || a == "-Z" || a == "-t" || a == "-p" {
			return ""
		}
		if a == "-d" && i+1 < len(args) {
			rawTargetDir = args[i+1]
			targetDir = resolvePathForPolicy(cwd, expandHomePrefix(rawTargetDir))
			i++
			continue
		}
		if strings.HasPrefix(a, "-d") && len(a) > 2 {
			rawTargetDir = a[2:]
			targetDir = resolvePathForPolicy(cwd, expandHomePrefix(rawTargetDir))
			continue
		}
	}
	if !isAllowedReadOnlyWriteTarget(rawTargetDir, targetDir, brainDir, extraScratchRoots) {
		return fmt.Sprintf("Read-only mode: unzip cannot extract into workspace %q", targetDir)
	}
	return ""
}

func checkReadOnlyTarViolation(args []string, cwd, brainDir string, extraScratchRoots []string) string {
	isList := false
	isCreate := false
	isExtract := false
	isModify := false
	toStdout := false
	archiveFile := ""
	rawTargetDir := ""
	targetDir := cwd

	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		switch {
		case a == "--list":
			isList = true
		case a == "--create":
			isCreate = true
		case a == "--extract" || a == "--get":
			isExtract = true
		case a == "--append" || a == "--update" || a == "--delete" || a == "--catenate" || a == "--concatenate":
			isModify = true
		case a == "--to-stdout":
			toStdout = true
		case a == "--file" && i+1 < len(args):
			archiveFile = args[i+1]
			i++
		case strings.HasPrefix(a, "--file="):
			archiveFile = strings.TrimPrefix(a, "--file=")
		case a == "--directory" && i+1 < len(args):
			rawTargetDir = args[i+1]
			targetDir = resolvePathForPolicy(cwd, expandHomePrefix(rawTargetDir))
			i++
		case strings.HasPrefix(a, "--directory="):
			rawTargetDir = strings.TrimPrefix(a, "--directory=")
			targetDir = resolvePathForPolicy(cwd, expandHomePrefix(rawTargetDir))
		case strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1:
			flags := a[1:]
			for j := 0; j < len(flags); j++ {
				switch flags[j] {
				case 't':
					isList = true
				case 'c':
					isCreate = true
				case 'x':
					isExtract = true
				case 'r', 'u', 'A':
					isModify = true
				case 'O':
					toStdout = true
				case 'f':
					if j+1 < len(flags) {
						archiveFile = flags[j+1:]
					} else if i+1 < len(args) {
						i++
						archiveFile = args[i]
					}
					j = len(flags)
				case 'C':
					var d string
					if j+1 < len(flags) {
						d = flags[j+1:]
					} else if i+1 < len(args) {
						i++
						d = args[i]
					}
					if d != "" {
						rawTargetDir = d
						targetDir = resolvePathForPolicy(cwd, expandHomePrefix(d))
					}
					j = len(flags)
				}
			}
		case i == 0 && !strings.HasPrefix(a, "-"):
			// Old-style tar keyletters without leading dash (e.g. `tar cf out.tar src.txt`).
			for j := 0; j < len(a); j++ {
				switch a[j] {
				case 't':
					isList = true
				case 'c':
					isCreate = true
				case 'x':
					isExtract = true
				case 'r', 'u', 'A':
					isModify = true
				case 'O':
					toStdout = true
				case 'f':
					if i+1 < len(args) {
						i++
						archiveFile = args[i]
					}
				}
			}
		}
	}

	if isList && !isCreate && !isExtract && !isModify {
		return ""
	}
	if isCreate || isModify {
		if archiveFile == "-" || isNullTarget(archiveFile) {
			return ""
		}
		if archiveFile == "" {
			return "Read-only mode: tar archive modification is not allowed"
		}
		resolved := resolvePathForPolicy(cwd, expandHomePrefix(archiveFile))
		if !isAllowedReadOnlyWriteTarget(archiveFile, resolved, brainDir, extraScratchRoots) {
			return fmt.Sprintf("Read-only mode: tar cannot write archive %q in workspace", archiveFile)
		}
		return ""
	}
	if isExtract {
		if toStdout {
			return ""
		}
		if !isAllowedReadOnlyWriteTarget(rawTargetDir, targetDir, brainDir, extraScratchRoots) {
			return fmt.Sprintf("Read-only mode: tar cannot extract into workspace %q", targetDir)
		}
	}
	return ""
}

func nonFlagArgs(args []string) []string {
	var out []string
	pastDash := false
	for _, a := range args {
		if !pastDash && a == "--" {
			pastDash = true
			continue
		}
		if !pastDash && strings.HasPrefix(a, "-") && len(a) > 1 {
			continue
		}
		out = append(out, a)
	}
	return out
}

func isSafeAutoCommand(bin string, args []string) (bool, string, string) {
	switch bin {
	case "true", "false", ":", "[", "[[", "test",
		"echo", "printf", "pwd", "ls", "dir",
		"cat", "head", "tail", "wc", "nl", "od", "xxd", "hexdump",
		"stat", "file", "realpath", "readlink", "dirname", "basename",
		"which", "type", "uname", "whoami", "id", "hostname", "arch", "nproc",
		"date", "sleep", "seq", "yes",
		"tr", "cut", "paste", "sort", "uniq", "comm", "diff", "cmp",
		"grep", "egrep", "fgrep", "rg", "jq", "yq",
		"sha256sum", "sha1sum", "md5sum", "shasum", "b2sum", "base64",
		"gzip", "gunzip", "zcat", "mktemp", "tee",
		"mkdir", "touch", "cp", "mv", "ln", "chmod",
		"export", "unset", "local", "declare", "typeset", "readonly",
		"shift", "return", "exit", "wait", "jobs", "fg", "bg", "trap",
		"read", "mapfile", "readarray", "getopts", "hash", "times", "printenv", "env", "xargs":
		return true, "", ""

	case "command", "builtin":
		return true, "", ""

	case "sed":
		return true, "", ""

	case "awk", "gawk", "mawk":
		for _, a := range args {
			if awkSystemCallRe.MatchString(a) {
				return false, "awk program invoking system() requires approval", "high"
			}
			if awkPipeGetlineRe.MatchString(a) || awkPrintPipeRe.MatchString(a) {
				return false, "awk program piping to/from shell commands requires approval", "high"
			}
		}
		return true, "", ""

	case "find":
		for _, a := range args {
			switch a {
			case "-exec", "-execdir", "-ok", "-okdir", "-delete":
				return false, fmt.Sprintf("find %s executes commands or deletes files and requires approval", a), "high"
			}
			if strings.HasPrefix(a, "-fprint") || a == "-fls" {
				return false, fmt.Sprintf("find %s writes arbitrary files and requires approval", a), "medium"
			}
		}
		return true, "", ""

	case "tar":
		for _, a := range args {
			if a == "-P" || a == "--absolute-names" {
				return false, "tar --absolute-names can overwrite outside paths and requires approval", "high"
			}
		}
		return true, "", ""

	case "go":
		sub, rest := extractCLISubcommand("go", args)
		switch sub {
		case "", "version", "env", "list", "vet", "build", "test", "doc", "fmt", "tool":
			// `go build -o ../outside` is caught by checkArgvPaths below.
			return true, "", ""
		case "mod":
			if len(rest) > 0 {
				switch rest[0] {
				case "tidy", "download", "verify", "graph", "why":
					return true, "", ""
				}
			}
		}
		return false, fmt.Sprintf("go %s requires approval", sub), "medium"

	case "gofmt", "golangci-lint", "staticcheck", "tsc", "eslint", "biome", "vitest", "jest", "pytest":
		return true, "", ""

	case "prettier":
		return true, "", ""

	case "bun":
		if hasAnyFlag(args, "-e", "--eval", "-p", "--print") {
			return false, "Inline bun -e execution requires approval (use the JavaScript tool instead)", "medium"
		}
		for _, a := range args {
			if a == "-g" || a == "--global" {
				return false, "Global package installation (bun -g) requires approval", "medium"
			}
		}
		sub, _ := extractCLISubcommand("bun", args)
		switch sub {
		case "", "test", "run", "pm", "x":
			if len(args) == 0 {
				return false, "", "medium"
			}
			return true, "", ""
		}
		if hasAnyFlag(args, "--version", "-v") {
			return true, "", ""
		}
		return false, fmt.Sprintf("bun %s requires approval", sub), "medium"

	case "npm", "pnpm", "yarn":
		for _, a := range args {
			if a == "-g" || a == "--global" {
				return false, fmt.Sprintf("Global package installation (%s -g) requires approval", bin), "medium"
			}
		}
		sub, _ := extractCLISubcommand(bin, args)
		switch sub {
		case "test", "t", "tst", "run", "run-script", "list", "ls", "why", "outdated", "pack":
			return true, "", ""
		case "publish":
			return false, fmt.Sprintf("Publishing package (%s publish) requires approval", bin), "high"
		}
		if hasAnyFlag(args, "--version", "-v") {
			return true, "", ""
		}
		return false, fmt.Sprintf("%s %s requires approval", bin, sub), "medium"

	case "node":
		if hasAnyFlag(args, "--version", "-v") {
			return true, "", ""
		}
		if hasAnyFlag(args, "--check", "-c") && !hasAnyFlag(args, "-e", "--eval", "-p", "--print") {
			return true, "", ""
		}
		return false, "node execution requires approval (use the JavaScript tool for sandboxed JS)", "medium"

	case "python", "python3":
		if hasAnyFlag(args, "--version", "-V") {
			return true, "", ""
		}
		if len(args) >= 2 && args[0] == "-m" && (args[1] == "pytest" || args[1] == "unittest" || args[1] == "py_compile" || args[1] == "json.tool") {
			return true, "", ""
		}
		return false, fmt.Sprintf("%s execution requires approval", bin), "medium"

	case "cargo":
		sub, _ := extractCLISubcommand("cargo", args)
		switch sub {
		case "check", "test", "build", "clippy", "fmt", "metadata", "tree", "version":
			return true, "", ""
		case "publish":
			return false, "cargo publish requires approval", "high"
		}
		if hasAnyFlag(args, "--version", "-V") {
			return true, "", ""
		}
		return false, fmt.Sprintf("cargo %s requires approval", sub), "medium"

	case "rustc", "zig":
		if hasAnyFlag(args, "--version", "-V", "version") {
			return true, "", ""
		}
		return false, fmt.Sprintf("%s execution requires approval", bin), "medium"
	}

	return false, "", "medium"
}

func hasAnyFlag(args []string, flags ...string) bool {
	set := make(map[string]bool, len(flags))
	for _, f := range flags {
		set[f] = true
	}
	for _, a := range args {
		if set[a] {
			return true
		}
	}
	return false
}

func commandWritesPaths(bin string, args []string) bool {
	switch bin {
	case "mkdir", "touch", "cp", "mv", "ln", "chmod", "chown", "tee", "gofmt",
		"install", "dd", "rsync", "truncate", "zip", "patch":
		return true
	case "tar":
		return tarCommandWrites(args)
	case "unzip":
		for _, a := range args {
			if a == "-l" || a == "-Z" || a == "-t" || a == "-p" {
				return false
			}
		}
		return true
	case "sed", "perl", "ruby":
		for _, a := range args {
			if a == "-i" || strings.HasPrefix(a, "-i") || a == "--in-place" || strings.HasPrefix(a, "--in-place=") {
				return true
			}
		}
	}
	return false
}

func tarCommandWrites(args []string) bool {
	isListOnly := false
	for i, a := range args {
		if a == "--" {
			break
		}
		switch {
		case a == "--create" || a == "--extract" || a == "--get" || a == "--append" || a == "--update" || a == "--delete":
			return true
		case a == "--list" || a == "--diff" || a == "--compare":
			isListOnly = true
		case strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--"):
			if strings.ContainsAny(a[1:], "cxru") {
				return true
			}
			if strings.ContainsAny(a[1:], "td") {
				isListOnly = true
			}
		case i == 0 && !strings.HasPrefix(a, "-") && len(a) > 0:
			// Old-style BSD tar flags as first arg without leading dash (e.g. `tar cf ...` / `tar tf ...`).
			if strings.ContainsAny(a, "cxru") {
				return true
			}
			if strings.ContainsAny(a, "td") {
				isListOnly = true
			}
		}
	}
	return !isListOnly
}

// argvMentionsSensitiveDaemonPath inspects command arguments and inline script
// bodies (such as `python3 -c "..."` or `node -e "..."`) for references to
// protected daemon roots or internal daemon credential/config paths.
func argvMentionsSensitiveDaemonPath(bin string, args []string, cwd, brainDir string, extraReadOnlyRoots, extraScratchRoots []string) (string, bool) {
	if len(args) == 0 {
		return "", false
	}
	var allowedRoots []string
	if strings.TrimSpace(brainDir) != "" {
		allowedRoots = append(allowedRoots, brainDir)
	}
	for _, r := range extraReadOnlyRoots {
		if strings.TrimSpace(r) != "" {
			allowedRoots = append(allowedRoots, r)
		}
	}
	for _, r := range extraScratchRoots {
		if strings.TrimSpace(r) != "" {
			allowedRoots = append(allowedRoots, r)
		}
	}

	var allowedSubMarkers []string
	appendUniqueMarker := func(dst *[]string, v string) {
		if v == "" {
			return
		}
		for _, cur := range *dst {
			if cur == v {
				return
			}
		}
		*dst = append(*dst, v)
	}
	addSlashVariants := func(dst *[]string, sl string) {
		if sl == "" {
			return
		}
		// Register MSYS/Cygwin drive forms (/cygdrive/c/... and /c/...) alongside
		// c:/... so Windows inline scripts referencing brain/scratch/RO roots via
		// Git-Bash paths work while still catching sibling/slot/custom daemon paths.
		if len(sl) >= 2 && isASCIIAlpha(sl[0]) && sl[1] == ':' && (len(sl) == 2 || sl[2] == '/') {
			drive := sl[:1]
			rest := sl[2:]
			appendUniqueMarker(dst, "/cygdrive/"+drive+rest)
			appendUniqueMarker(dst, "/"+drive+rest)
		}
		appendUniqueMarker(dst, sl)
	}
	addMarker := func(dst *[]string, p string) {
		p = normalizePlatformPath(strings.TrimSpace(p))
		if p == "" {
			return
		}
		sl := strings.ToLower(strings.TrimRight(filepath.ToSlash(filepath.Clean(p)), "/"))
		addSlashVariants(dst, sl)
		if c, err := canonicalOrParent(p); err == nil && c != "" {
			cs := strings.ToLower(strings.TrimRight(filepath.ToSlash(filepath.Clean(c)), "/"))
			if cs != "" && cs != sl {
				addSlashVariants(dst, cs)
			}
		}
	}
	for _, r := range allowedRoots {
		addMarker(&allowedSubMarkers, r)
	}

	var rootMarkers []string
	for _, r := range ProtectedDaemonRoots() {
		addMarker(&rootMarkers, r)
	}
	staticMarkers := []string{
		"/.indirect-code/",
		"admin-ipc.json",
		"secrets.enc",
		"secrets.json",
		"secrets_transport.key",
		"mcp_secrets.json",
		"mcp_oauth_tokens.json",
		"/mcp_pids/",
	}
	inlineEval := isInlineEvalInvocation(bin, args)

	// Scan all arguments so hard-blocked mentions (admin-ipc.json / HarnessAssistant
	// daemon secrets) ALWAYS win over earlier generic sensitive daemon mentions.
	bestMention := ""
	bestRank := 0
	recordMention := func(raw string) bool {
		rank := 1
		if isAdminIPCFilePath(raw) || strings.Contains(strings.ToLower(raw), "admin-ipc.json") {
			rank = 3
		} else if isHardBlockedDaemonMention(raw) {
			rank = 2
		}
		if rank > bestRank {
			bestRank = rank
			bestMention = raw
		}
		return rank == 3
	}

	for i, raw := range args {
		if raw == "" {
			continue
		}
		norm := normalizeMentionPathText(raw)
		if strings.Contains(norm, "~/.indirect-code") || strings.Contains(norm, "$home/.indirect-code") || strings.Contains(norm, "${home}/.indirect-code") {
			if recordMention(raw) {
				return bestMention, true
			}
			continue
		}
		if containsIdentToken(norm, "indirect_data_dir") && strings.Contains(norm, "config.json") {
			if recordMention(raw) {
				return bestMention, true
			}
			continue
		}
		hasDotDot := containsPathTraversalDotDot(norm)
		if hasDotDot {
			// For non-inline-eval standalone path tokens (e.g. `ls "$SWARM_SCRATCH/env/../package.json"`),
			// permit lexical `..` ONLY when both the cleaned path and step-by-step symlink-resolved
			// canonical path stay strictly inside brainDir / extraReadOnlyRoots / extraScratchRoots.
			if !inlineEval && !isCodeArgPosition(bin, args, i) &&
				isSafeStandaloneAllowedDotDotPath(raw, cwd, allowedRoots, rootMarkers, staticMarkers) {
				continue
			}
			// Dynamic inline code combining SWARM_SCRATCH or BRAIN_DIR with `..`
			// (e.g. `node -e "fs.readFileSync(process.env.SWARM_SCRATCH + '/../state.json')"`)
			// cannot be statically proven safe and must stay gated even in full mode.
			if len(extraScratchRoots) > 0 && containsIdentToken(norm, "swarm_scratch") {
				if recordMention(raw) {
					return bestMention, true
				}
				continue
			}
			if strings.TrimSpace(brainDir) != "" && containsIdentToken(norm, "brain_dir") {
				if recordMention(raw) {
					return bestMention, true
				}
				continue
			}
		}
		scrubbed := norm
		if !hasDotDot {
			for _, okSub := range allowedSubMarkers {
				if okSub != "" {
					scrubbed = stripAllowedSubMarker(scrubbed, okSub)
				}
			}
		}
		if hasAnyMentionMarker(scrubbed, staticMarkers, rootMarkers) {
			if recordMention(raw) {
				return bestMention, true
			}
		}
	}
	if bestMention != "" {
		return bestMention, true
	}
	return "", false
}

func hasAnyMentionMarker(s string, staticMarkers, rootMarkers []string) bool {
	for _, m := range staticMarkers {
		if strings.Contains(s, m) {
			return true
		}
	}
	for _, rm := range rootMarkers {
		if len(rm) < 4 {
			continue
		}
		if strings.Contains(s, rm) {
			return true
		}
	}
	return false
}

func isCodeArgPosition(bin string, args []string, idx int) bool {
	switch bin {
	case "sh", "bash", "zsh", "dash", "ksh", "ash", "fish", "unish", "cmd", "powershell", "pwsh":
		return true
	case "awk", "gawk", "mawk", "sed", "jq", "yq":
		if idx > 0 {
			prev := args[idx-1]
			if prev == "-e" || prev == "-f" {
				return true
			}
		}
		if !hasExplicitPatternFlag(bin, args) {
			nonFlags := 0
			for j := 0; j <= idx; j++ {
				if args[j] == "--" {
					break
				}
				if strings.HasPrefix(args[j], "-") && len(args[j]) > 1 {
					if flagTakesNonPathValue(bin, args[j]) {
						j++
					}
					continue
				}
				nonFlags++
				if j == idx && nonFlags == 1 {
					return true
				}
			}
		}
	case "node", "bun", "deno", "python", "python3", "perl", "ruby", "php":
		if idx > 0 {
			switch args[idx-1] {
			case "-e", "--eval", "-p", "--print", "-c", "-r", "-E":
				return true
			}
		}
		a := args[idx]
		if strings.HasPrefix(a, "-e") || strings.HasPrefix(a, "-c") || strings.HasPrefix(a, "-r") ||
			strings.HasPrefix(a, "-p") || strings.HasPrefix(a, "-E") ||
			strings.HasPrefix(a, "--eval=") || strings.HasPrefix(a, "--print=") {
			return true
		}
	}
	return false
}

// isSafeStandaloneAllowedDotDotPath reports whether raw is a single plain path
// argument (never inline code) whose cleaned lexical path AND step-by-step
// symlink/junction-resolved canonical path stay strictly inside one of
// allowedRoots (brainDir / extraReadOnlyRoots / extraScratchRoots) without
// traversing outside the root at any segment or referencing sensitive daemon
// markers inside the relative tail.
func isSafeStandaloneAllowedDotDotPath(raw, cwd string, allowedRoots, rootMarkers, staticMarkers []string) bool {
	if raw == "" || len(allowedRoots) == 0 {
		return false
	}
	if strings.ContainsAny(raw, "\"'`\n\r\t\x00;$|&<>") {
		return false
	}
	candidate := raw
	if strings.HasPrefix(raw, "--") {
		eq := strings.IndexByte(raw, '=')
		if eq <= 2 || eq == len(raw)-1 {
			return false
		}
		switch strings.ToLower(raw[:eq]) {
		case "--eval", "--print", "--exec", "--command", "--code", "--expression":
			return false
		}
		candidate = raw[eq+1:]
		if strings.Contains(candidate, "=") {
			return false
		}
	} else if strings.HasPrefix(raw, "-") {
		return false
	}
	if strings.Contains(candidate, "://") {
		localPath, remoteHost, isFile := parseFileURLArg(candidate)
		if !isFile || remoteHost != "" || localPath == "" {
			return false
		}
		candidate = localPath
	}

	normCand := normalizePlatformPath(expandHomePrefix(candidate))
	if !filepath.IsAbs(normCand) {
		if cwd == "" {
			return false
		}
		normCand = joinUncleanedAbs(cwd, normCand)
	}
	if !filepath.IsAbs(normCand) {
		return false
	}
	if hasGlobTailTraversal(candidate) || hasGlobTailTraversal(normCand) {
		return false
	}

	for _, root := range allowedRoots {
		r := normalizePlatformPath(strings.TrimSpace(root))
		if r == "" {
			continue
		}
		if !isLexicallyUnderRoots(normCand, r) {
			continue
		}
		canon, strictlyUnder, err := canonicalizeStepByStep(normCand, []string{r})
		if err != nil || !strictlyUnder {
			continue
		}
		rCanon, rerr := canonicalOrParent(r)
		if rerr != nil || rCanon == "" {
			rCanon = filepath.Clean(r)
		}
		rel, relErr := filepath.Rel(rCanon, canon)
		if relErr != nil {
			continue
		}
		relNorm := "/"
		if rel != "." {
			relNorm = normalizeMentionPathText("/" + rel)
		}
		if hasAnyMentionMarker(relNorm, staticMarkers, rootMarkers) {
			return false
		}
		return true
	}
	return false
}

// containsIdentToken reports whether s contains ident as a standalone ASCII
// identifier token (not adjacent to another identifier character).
func containsIdentToken(s, ident string) bool {
	if ident == "" || len(s) < len(ident) {
		return false
	}
	isIdent := func(ch byte) bool {
		return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_'
	}
	for off := 0; off <= len(s)-len(ident); {
		idx := strings.Index(s[off:], ident)
		if idx < 0 {
			return false
		}
		start := off + idx
		end := start + len(ident)
		prevOK := start == 0 || !isIdent(s[start-1])
		nextOK := end == len(s) || !isIdent(s[end])
		if prevOK && nextOK {
			return true
		}
		off = start + 1
	}
	return false
}

// normalizeMentionPathText lowercases raw, normalizes backslashes to forward
// slashes across all OSes, and collapses repeated slashes so escaped Windows
// paths (e.g. `C:\\Users\\...\\.indirect-code\\...`) match both allowed
// brain/scratch roots and sensitive daemon markers consistently.
func normalizeMentionPathText(raw string) string {
	lower := strings.ToLower(raw)
	var b strings.Builder
	b.Grow(len(lower))
	prevSlash := false
	for i := 0; i < len(lower); i++ {
		ch := lower[i]
		if ch == '\\' || ch == '/' {
			if !prevSlash {
				b.WriteByte('/')
				prevSlash = true
			}
			continue
		}
		prevSlash = false
		b.WriteByte(ch)
	}
	return b.String()
}

// containsPathTraversalDotDot reports whether s contains a parent-directory
// traversal segment ("..") rather than a multi-dot operator/ellipsis ("...",
// e.g. JS spread `{ ...process.env }`) or identifier-bounded range ("0..10",
// "HEAD~1..HEAD"). Any standalone two-dot token (such as "../", "/..", "'..'",
// `".."`, or "path.join(d, '..')") returns true.
func containsPathTraversalDotDot(s string) bool {
	isIdent := func(ch byte) bool {
		return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_'
	}
	for i := 0; i < len(s); {
		if s[i] != '.' {
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '.' {
			j++
		}
		if j-i == 2 {
			prevIdent := i > 0 && isIdent(s[i-1])
			nextIdent := j < len(s) && isIdent(s[j])
			if !prevIdent && !nextIdent {
				return true
			}
		}
		i = j
	}
	return false
}

// stripAllowedSubMarker removes occurrences of an allowed subpath marker (such as
// brainDir or an extraReadOnlyRoot) only when followed by a path/token boundary,
// so sibling paths sharing the same prefix (e.g. brainDir + "-other") stay intact.
func stripAllowedSubMarker(s, sub string) string {
	if sub == "" {
		return s
	}
	var b strings.Builder
	for {
		idx := strings.Index(s, sub)
		if idx < 0 {
			if b.Len() == 0 {
				return s
			}
			b.WriteString(s)
			return b.String()
		}
		end := idx + len(sub)
		atBoundary := end == len(s)
		if !atBoundary {
			next := s[end]
			atBoundary = next < 0x80 && !((next >= 'a' && next <= 'z') || (next >= '0' && next <= '9') || next == '_' || next == '-' || next == '.')
		}
		if atBoundary {
			b.WriteString(s[:idx])
		} else {
			b.WriteString(s[:end])
		}
		s = s[end:]
	}
}

func checkArgvPaths(
	bin string,
	argv []string,
	dyn []bool,
	cwd, workspace, brainDir, accessMode string,
	projectReadOnly bool,
	rules []PermissionRule,
	writes bool,
	opts ToolPolicyOptions,
) *PolicyEvaluation {
	// Commands whose non-flag arguments are patterns/expressions rather than solely paths:
	// skip non-path positional arg0 (e.g. `grep PATTERN FILE`, `sed SCRIPT FILE`, `jq FILTER FILE`).
	args := argv[1:]
	argDyn := innerDynOffset(dyn, 1)
	skipFirstNonFlag := false
	switch bin {
	case "grep", "egrep", "fgrep", "rg", "jq", "yq", "awk", "gawk", "mawk", "sed":
		if !hasExplicitPatternFlag(bin, args) {
			skipFirstNonFlag = true
		}
	case "echo", "printf", "export", "unset", "local", "declare", "typeset", "readonly",
		"sleep", "seq", "yes", "tr", "date", "uname", "whoami", "id", "wait", "jobs", "return", "exit":
		return nil
	case "go", "bun", "npm", "pnpm", "yarn", "cargo":
		// Only inspect explicit path-looking arguments (starting with `/`, `~`, `..`, `./`, `.\`, or `-o <path>` / `-C <path>`).
		return checkExplicitPathArgsOnly(argv, dyn, cwd, workspace, brainDir, accessMode, projectReadOnly, rules, opts)
	case "tar":
		return checkTarArgvPaths(args, argDyn, cwd, workspace, brainDir, accessMode, projectReadOnly, rules, opts)
	}

	fsEvalMode := "auto"
	if accessMode == "full" {
		fsEvalMode = "full"
	}

	nonFlagSeen := 0
	pastDash := false
	var firstAsk *PolicyEvaluation
	recordPathAsk := func(ev PolicyEvaluation) {
		ev.Meta.AccessMode = accessMode
		if firstAsk == nil || (!firstAsk.sensitiveDaemon && !firstAsk.explicitRuleAsk && (ev.sensitiveDaemon || ev.explicitRuleAsk)) {
			cp := ev
			firstAsk = &cp
		}
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		isDyn := i < len(argDyn) && argDyn[i]
		if !pastDash && a == "--" {
			pastDash = true
			continue
		}
		// Special handling for `dd of=<path>` / `if=<path>`.
		if bin == "dd" && !isDyn {
			if strings.HasPrefix(a, "of=") {
				target := a[len("of="):]
				if target != "" && !isNullTarget(target) {
					resolved := resolvePathForPolicy(cwd, expandHomePrefix(target))
					ev := EvaluateFSCheckWithOptions("fs_write", "", resolved, target, fsEvalMode, workspace, brainDir, projectReadOnly, rules, opts)
					if ev.Verdict == VerdictDeny {
						ev.Meta.AccessMode = accessMode
						return &ev
					}
					if ev.Verdict == VerdictAsk {
						recordPathAsk(ev)
					}
				}
				continue
			}
			if strings.HasPrefix(a, "if=") {
				target := a[len("if="):]
				if target != "" && !isNullTarget(target) {
					resolved := resolvePathForPolicy(cwd, expandHomePrefix(target))
					ev := EvaluateFSCheckWithOptions("fs_read", "", resolved, target, fsEvalMode, workspace, brainDir, projectReadOnly, rules, opts)
					if ev.Verdict == VerdictDeny {
						ev.Meta.AccessMode = accessMode
						return &ev
					}
					if ev.Verdict == VerdictAsk {
						recordPathAsk(ev)
					}
				}
				continue
			}
		}
		// Special handling for `cp`/`mv`/`ln`/`install` destination directory flags (`-t <dir>`, `--target-directory=<dir>`).
		if (bin == "cp" || bin == "mv" || bin == "ln" || bin == "install") && !pastDash {
			var targetDir string
			consumedNext := false
			if (a == "-t" || a == "--target-directory") && i+1 < len(args) {
				targetDir = args[i+1]
				consumedNext = true
			} else if strings.HasPrefix(a, "-t") && len(a) > 2 {
				targetDir = a[2:]
			} else if strings.HasPrefix(a, "--target-directory=") {
				targetDir = strings.TrimPrefix(a, "--target-directory=")
			}
			if targetDir != "" && !isNullTarget(targetDir) {
				resolved := resolvePathForPolicy(cwd, expandHomePrefix(targetDir))
				ev := EvaluateFSCheckWithOptions("fs_write", "", resolved, targetDir, fsEvalMode, workspace, brainDir, projectReadOnly, rules, opts)
				if ev.Verdict == VerdictDeny {
					ev.Meta.AccessMode = accessMode
					return &ev
				}
				if ev.Verdict == VerdictAsk {
					recordPathAsk(ev)
				}
				if consumedNext {
					i++
				}
				continue
			}
		}
		// Special handling for `unzip -d <dir>` / `-d<dir>` destination directory.
		if bin == "unzip" && !pastDash {
			unzipCap := "fs_read"
			if writes {
				unzipCap = "fs_write"
			}
			if a == "-d" && i+1 < len(args) {
				target := args[i+1]
				if target != "" && !isNullTarget(target) {
					resolved := resolvePathForPolicy(cwd, expandHomePrefix(target))
					ev := EvaluateFSCheckWithOptions(unzipCap, "", resolved, target, fsEvalMode, workspace, brainDir, projectReadOnly, rules, opts)
					if ev.Verdict == VerdictDeny {
						ev.Meta.AccessMode = accessMode
						return &ev
					}
					if ev.Verdict == VerdictAsk {
						recordPathAsk(ev)
					}
				}
				i++
				continue
			}
			if strings.HasPrefix(a, "-d") && len(a) > 2 {
				target := a[2:]
				if target != "" && !isNullTarget(target) {
					resolved := resolvePathForPolicy(cwd, expandHomePrefix(target))
					ev := EvaluateFSCheckWithOptions(unzipCap, "", resolved, target, fsEvalMode, workspace, brainDir, projectReadOnly, rules, opts)
					if ev.Verdict == VerdictDeny {
						ev.Meta.AccessMode = accessMode
						return &ev
					}
					if ev.Verdict == VerdictAsk {
						recordPathAsk(ev)
					}
				}
				continue
			}
		}
		if !pastDash && strings.HasPrefix(a, "-") && len(a) > 1 {
			// Skip flag value for flags taking non-path arguments (`-e PATTERN`, `-n 10`, `-d :`, etc.)
			if flagTakesNonPathValue(bin, a) {
				i++
			}
			continue
		}
		nonFlagSeen++
		if skipFirstNonFlag && nonFlagSeen == 1 {
			continue
		}
		if isDyn || a == "" || a == "-" || isNullTarget(a) || isURLArg(a) {
			continue
		}
		pathArg := a
		if localPath, remoteHost, isFile := parseFileURLArg(a); isFile {
			if remoteHost != "" {
				if isCloudMetadataHost(remoteHost) {
					return &PolicyEvaluation{
						Verdict: VerdictDeny,
						Meta: ToolApprovalMeta{
							Capability: "net",
							Target:     remoteHost,
							Reason:     fmt.Sprintf("Cloud metadata endpoint %q is blocked", remoteHost),
						},
					}
				}
				return &PolicyEvaluation{
					Verdict: VerdictDeny,
					Meta: ToolApprovalMeta{
						Capability: "fs_read",
						Target:     a,
						Reason:     fmt.Sprintf("Remote file URL %q is not allowed", a),
					},
				}
			}
			if localPath == "" {
				return &PolicyEvaluation{
					Verdict: VerdictDeny,
					Meta: ToolApprovalMeta{
						Capability: "fs_read",
						Target:     a,
						Reason:     fmt.Sprintf("Invalid file URL %q is not allowed", a),
					},
				}
			}
			pathArg = localPath
		}
		// For `cp`/`ln`/`install`/`rsync src dst`, earlier args are read, last arg is write.
		// For `unzip archive.zip`, the positional archive argument is read (writes go to `-d` or cwd).
		// For `mv src dst`, BOTH source (deleted/moved) and destination are mutations!
		capKind := "fs_read"
		if writes {
			if bin == "unzip" {
				capKind = "fs_read"
			} else if (bin == "cp" || bin == "ln" || bin == "install" || bin == "rsync") && i < len(args)-1 {
				capKind = "fs_read"
			} else {
				capKind = "fs_write"
			}
		}
		resolved := resolvePathForPolicy(cwd, expandHomePrefix(pathArg))
		ev := EvaluateFSCheckWithOptions(capKind, "", resolved, a, fsEvalMode, workspace, brainDir, projectReadOnly, rules, opts)
		if ev.Verdict == VerdictDeny {
			ev.Meta.AccessMode = accessMode
			return &ev
		}
		if ev.Verdict == VerdictAsk {
			recordPathAsk(ev)
		}
	}
	return firstAsk
}

func checkTarArgvPaths(
	args []string,
	argDyn []bool,
	cwd, workspace, brainDir, accessMode string,
	projectReadOnly bool,
	rules []PermissionRule,
	opts ToolPolicyOptions,
) *PolicyEvaluation {
	fsEvalMode := "auto"
	if accessMode == "full" {
		fsEvalMode = "full"
	}
	isList := false
	isCreate := false
	isExtract := false
	isModify := false
	toStdout := false
	archiveFile := ""
	archiveDyn := false
	targetDirRaw := ""
	targetDir := cwd
	hasExplicitDir := false
	var positional []string

	pastDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		isDyn := i < len(argDyn) && argDyn[i]
		if !pastDash && a == "--" {
			pastDash = true
			continue
		}
		if pastDash {
			if !isDyn {
				positional = append(positional, a)
			}
			continue
		}
		switch {
		case a == "--list" || a == "--diff" || a == "--compare":
			isList = true
		case a == "--create":
			isCreate = true
		case a == "--extract" || a == "--get":
			isExtract = true
		case a == "--append" || a == "--update" || a == "--delete" || a == "--catenate" || a == "--concatenate":
			isModify = true
		case a == "--to-stdout":
			toStdout = true
		case a == "--file" && i+1 < len(args):
			archiveFile = args[i+1]
			archiveDyn = i+1 < len(argDyn) && argDyn[i+1]
			i++
		case strings.HasPrefix(a, "--file="):
			archiveFile = strings.TrimPrefix(a, "--file=")
			archiveDyn = isDyn
		case a == "--directory" && i+1 < len(args):
			if !(i+1 < len(argDyn) && argDyn[i+1]) {
				targetDirRaw = args[i+1]
				targetDir = resolvePath(cwd, expandHomePrefix(targetDirRaw))
				hasExplicitDir = true
			}
			i++
		case strings.HasPrefix(a, "--directory="):
			if !isDyn {
				targetDirRaw = strings.TrimPrefix(a, "--directory=")
				targetDir = resolvePath(cwd, expandHomePrefix(targetDirRaw))
				hasExplicitDir = true
			}
		case strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1:
			flags := a[1:]
			for j := 0; j < len(flags); j++ {
				switch flags[j] {
				case 't', 'd':
					isList = true
				case 'c':
					isCreate = true
				case 'x':
					isExtract = true
				case 'r', 'u', 'A':
					isModify = true
				case 'O':
					toStdout = true
				case 'f':
					if j+1 < len(flags) {
						archiveFile = flags[j+1:]
						archiveDyn = isDyn
					} else if i+1 < len(args) {
						i++
						archiveFile = args[i]
						archiveDyn = i < len(argDyn) && argDyn[i]
					}
					j = len(flags)
				case 'C':
					var d string
					dDyn := false
					if j+1 < len(flags) {
						d = flags[j+1:]
						dDyn = isDyn
					} else if i+1 < len(args) {
						i++
						d = args[i]
						dDyn = i < len(argDyn) && argDyn[i]
					}
					if d != "" && !dDyn {
						targetDirRaw = d
						targetDir = resolvePath(cwd, expandHomePrefix(d))
						hasExplicitDir = true
					}
					j = len(flags)
				}
			}
		case i == 0 && !strings.HasPrefix(a, "-") && !isDyn:
			// Old-style BSD tar keyletters without leading dash (e.g. `tar cf out.tar src.txt`).
			for j := 0; j < len(a); j++ {
				switch a[j] {
				case 't', 'd':
					isList = true
				case 'c':
					isCreate = true
				case 'x':
					isExtract = true
				case 'r', 'u', 'A':
					isModify = true
				case 'O':
					toStdout = true
				case 'f':
					if i+1 < len(args) {
						i++
						archiveFile = args[i]
						archiveDyn = i < len(argDyn) && argDyn[i]
					}
				}
			}
		case strings.HasPrefix(a, "-"):
			continue
		default:
			if !isDyn {
				positional = append(positional, a)
			}
		}
	}

	var firstTarAsk *PolicyEvaluation
	checkPath := func(capKind, baseCwd, raw string) *PolicyEvaluation {
		if raw == "" || raw == "-" || isNullTarget(raw) {
			return nil
		}
		resolved := resolvePathForPolicy(baseCwd, expandHomePrefix(raw))
		ev := EvaluateFSCheckWithOptions(capKind, "", resolved, raw, fsEvalMode, workspace, brainDir, projectReadOnly, rules, opts)
		if ev.Verdict == VerdictDeny {
			ev.Meta.AccessMode = accessMode
			return &ev
		}
		if ev.Verdict == VerdictAsk {
			ev.Meta.AccessMode = accessMode
			if firstTarAsk == nil || (!firstTarAsk.sensitiveDaemon && !firstTarAsk.explicitRuleAsk && (ev.sensitiveDaemon || ev.explicitRuleAsk)) {
				cp := ev
				firstTarAsk = &cp
			}
		}
		return nil
	}

	if isCreate || isModify {
		if !archiveDyn {
			if ev := checkPath("fs_write", cwd, archiveFile); ev != nil {
				return ev
			}
		}
		if hasExplicitDir {
			if ev := checkPath("fs_read", cwd, targetDirRaw); ev != nil {
				return ev
			}
		}
		for _, p := range positional {
			if ev := checkPath("fs_read", targetDir, p); ev != nil {
				return ev
			}
		}
		return firstTarAsk
	}
	if isExtract {
		if !archiveDyn {
			if ev := checkPath("fs_read", cwd, archiveFile); ev != nil {
				return ev
			}
		}
		if !toStdout {
			if hasExplicitDir {
				if ev := checkPath("fs_write", cwd, targetDirRaw); ev != nil {
					return ev
				}
			} else if ev := checkPath("fs_write", cwd, "."); ev != nil {
				return ev
			}
		}
		return firstTarAsk
	}
	if isList || archiveFile != "" {
		if !archiveDyn {
			if ev := checkPath("fs_read", cwd, archiveFile); ev != nil {
				return ev
			}
		}
		if hasExplicitDir {
			if ev := checkPath("fs_read", cwd, targetDirRaw); ev != nil {
				return ev
			}
		}
	}
	return firstTarAsk
}

func checkExplicitPathArgsOnly(
	argv []string,
	dyn []bool,
	cwd, workspace, brainDir, accessMode string,
	projectReadOnly bool,
	rules []PermissionRule,
	opts ToolPolicyOptions,
) *PolicyEvaluation {
	fsEvalMode := "auto"
	if accessMode == "full" {
		fsEvalMode = "full"
	}
	var firstAsk *PolicyEvaluation
	recordAsk := func(ev PolicyEvaluation) {
		ev.Meta.AccessMode = accessMode
		if firstAsk == nil || (!firstAsk.sensitiveDaemon && !firstAsk.explicitRuleAsk && (ev.sensitiveDaemon || ev.explicitRuleAsk)) {
			cp := ev
			firstAsk = &cp
		}
	}
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		isDyn := i < len(dyn) && dyn[i]
		if isDyn {
			continue
		}
		if (a == "-o" || a == "-C" || a == "--cwd" || a == "--prefix") && i+1 < len(argv) {
			capKind := "fs_read"
			if a == "-o" {
				capKind = "fs_write"
			}
			target := argv[i+1]
			if !isNullTarget(target) {
				resolved := resolvePathForPolicy(cwd, expandHomePrefix(target))
				ev := EvaluateFSCheckWithOptions(capKind, "", resolved, target, fsEvalMode, workspace, brainDir, projectReadOnly, rules, opts)
				if ev.Verdict == VerdictDeny {
					ev.Meta.AccessMode = accessMode
					return &ev
				}
				if ev.Verdict == VerdictAsk {
					recordAsk(ev)
				}
			}
			i++
			continue
		}
		if looksLikeExplicitPathToken(a) && !isNullTarget(a) {
			// Skip Go package patterns like `./...` inside workspace (resolvePath handles `.` cleanly when stripped).
			cleanTok := strings.TrimSuffix(strings.TrimSuffix(a, "/..."), `\...`)
			if cleanTok == "" {
				cleanTok = "."
			}
			resolved := resolvePathForPolicy(cwd, expandHomePrefix(cleanTok))
			ev := EvaluateFSCheckWithOptions("fs_read", "", resolved, a, fsEvalMode, workspace, brainDir, projectReadOnly, rules, opts)
			if ev.Verdict == VerdictDeny {
				ev.Meta.AccessMode = accessMode
				return &ev
			}
			if ev.Verdict == VerdictAsk {
				recordAsk(ev)
			}
		}
	}
	return firstAsk
}

func looksLikeExplicitPathToken(a string) bool {
	if strings.HasPrefix(a, "-") || strings.Contains(a, "://") {
		return false
	}
	if a == ".." || strings.HasPrefix(a, "../") || strings.HasPrefix(a, `..\`) ||
		strings.HasPrefix(a, "/") || strings.HasPrefix(a, "~/") || strings.HasPrefix(a, `~\`) || a == "~" {
		return true
	}
	if len(a) >= 3 && ((a[0] >= 'a' && a[0] <= 'z') || (a[0] >= 'A' && a[0] <= 'Z')) && a[1] == ':' && (a[2] == '\\' || a[2] == '/') {
		return true
	}
	return false
}

func hasExplicitPatternFlag(bin string, args []string) bool {
	for _, a := range args {
		if a == "-e" || a == "-f" || strings.HasPrefix(a, "--regexp=") || strings.HasPrefix(a, "--file=") {
			return true
		}
	}
	return false
}

func flagTakesNonPathValue(bin, flag string) bool {
	if flag == "-t" && (bin == "cp" || bin == "mv" || bin == "ln" || bin == "install") {
		return false
	}
	switch flag {
	case "-e", "-m", "-A", "-B", "-C", "-n", "-c", "-d", "-f", "-k", "-t", "-g", "--glob", "--iglob", "-T", "--type", "--type-not":
		return bin != "tar"
	}
	switch bin {
	case "node", "bun", "deno", "python", "python3", "perl", "ruby", "php":
		switch flag {
		case "--eval", "-p", "--print":
			return true
		}
	}
	return false
}

// isURLArg reports whether s is a network URL argument (http://, https://,
// ftp://, ftps://, ws://, wss:// — case-insensitive) that must not be passed
// through filesystem/symlink path confinement checks. Non-network schemes such
// as file:// deliberately return false so they remain subject to filesystem
// path and protected-daemon checks.
func isURLArg(s string) bool {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < 5 {
		return false
	}
	idx := strings.Index(trimmed, "://")
	if idx <= 0 {
		return false
	}
	switch strings.ToLower(trimmed[:idx]) {
	case "http", "https", "ftp", "ftps", "ws", "wss":
		return true
	default:
		return false
	}
}

// parseFileURLArg checks whether raw uses the file: scheme (case-insensitive)
// and extracts either a local filesystem path or a non-local remote host (for
// remote UNC/SMB file://host/share URLs).
func parseFileURLArg(raw string) (localPath string, remoteHost string, isFileURL bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 5 || !strings.EqualFold(trimmed[:5], "file:") {
		return "", "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", true
	}
	host := strings.TrimSpace(u.Host)
	p := u.Path
	// Handle Windows drive letter parsed as Host: e.g. `file://C:/Users/...`
	// where url.Parse gives Host="C:" and Path="/Users/...".
	if len(host) == 2 && isASCIIAlpha(host[0]) && host[1] == ':' {
		p = host + p
		host = ""
	}
	if host != "" && !strings.EqualFold(host, "localhost") && host != "127.0.0.1" && host != "::1" && host != "[::1]" {
		return "", host, true
	}
	// Normalize RFC 8089 Windows drive URL `/C:/Users/...` -> `C:/Users/...`.
	if len(p) >= 3 && p[0] == '/' && isASCIIAlpha(p[1]) && p[2] == ':' {
		p = p[1:]
	}
	if p == "" && u.Opaque != "" {
		p = u.Opaque
	}
	return p, "", true
}

func (s *shellWalkState) checkScratchVarSpoofAssign(as *syntax.Assign) {
	if as == nil || as.Name == nil {
		return
	}
	name := as.Name.Value
	if name != "SWARM_SCRATCH" && name != "BRAIN_DIR" {
		return
	}
	info, exists := s.sensitiveVarTargets[name]
	if !exists {
		return
	}
	if info.readDeny {
		s.recordEval(PolicyEvaluation{
			Verdict: VerdictDeny,
			Meta: ToolApprovalMeta{
				Capability: "fs_read",
				Target:     info.target,
				Reason:     nonEmpty(info.readDenyReason, fmt.Sprintf("Path %q escapes allowed root via symlink", info.target)),
			},
		}, false)
		return
	}
	if info.readAsk {
		if ev, block := sensitiveDaemonReadEval(
			s.policyOpts,
			info.target,
			fmt.Sprintf("Reassigning %s to protected daemon path %q requires explicit one-time confirmation", name, info.target),
			fmt.Sprintf("Reassigning %s to protected daemon path %q is denied by host security settings", name, info.target),
			s.accessMode,
			"",
		); block {
			s.recordEval(ev, false)
		}
	}
}
