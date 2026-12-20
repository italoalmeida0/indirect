package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/italoalmeida0/unish/pkg/unish"
	"indirect/indirect-code-daemon/packages/qjs"
	"indirect/indirect-code-daemon/packages/unishcli"
)

// EnvRuntimeJailSpec is the internal environment variable used to propagate the
// full RuntimeJailSpec (including ControlPort, AccessMode, ProjectReadOnly,
// Workspace/Brain/Tmp roots, and PermissionRules) across child --js,
// --js-exec-direct, worker_threads.Worker, child_process.fork, and --sh/--sh-c
// invocations. QuickJS strips all __INDIRECT_* variables from JS process.env
// and re-injects this variable into child OS processes via ExtraChildEnv.
const EnvRuntimeJailSpec = "__INDIRECT_RUNTIME_JAIL_SPEC"

func init() {
	unishcli.RegisterEnvJailBuilder(buildUnishCLIEnvJail)
}

func buildUnishCLIEnvJail(rawEnv []string) (*unishcli.EnvJailSessionConfig, error) {
	var specJSON string
	hasSpecKey := false
	clean := make([]string, 0, len(rawEnv))
	for _, kv := range rawEnv {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			clean = append(clean, kv)
			continue
		}
		k, v := kv[:eq], kv[eq+1:]
		switch k {
		case EnvRuntimeJailSpec:
			hasSpecKey = true
			specJSON = strings.TrimSpace(v)
		case "__INDIRECT_JAIL_ROOTS", "__INDIRECT_READONLY_ROOTS",
			"__INDIRECT_FS_READ_ROOTS", "__INDIRECT_FS_WRITE_ROOTS",
			"__INDIRECT_NET_ALLOW", "__INDIRECT_SHELL_PATH",
			"__INDIRECT_SHELL_FLAG", "__INDIRECT_TMPDIR":
			// Strip internal sandbox transport variables from child shell env.
		default:
			clean = append(clean, kv)
		}
	}
	if !hasSpecKey {
		return nil, nil
	}
	if specJSON == "" {
		return nil, fmt.Errorf("empty %s", EnvRuntimeJailSpec)
	}
	var spec RuntimeJailSpec
	if err := json.Unmarshal([]byte(specJSON), &spec); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", EnvRuntimeJailSpec, err)
	}
	rt, err := NewPolicyRuntime(spec, clean, nil)
	if err != nil {
		return nil, err
	}
	return &unishcli.EnvJailSessionConfig{
		Jail:     rt.Jail(),
		Hook:     rt.Hook(),
		CleanEnv: rt.PrepareEnv(clean),
	}, nil
}

// RuntimeJailSpec describes the complete sandbox, policy rules, and control-port
// isolation configuration for one bash or run_code execution.
type RuntimeJailSpec struct {
	Workspace            string           `json:"workspace"`
	BrainDir             string           `json:"brainDir,omitempty"`
	TmpDir               string           `json:"tmpDir,omitempty"`
	ExtraRoots           []string         `json:"extraRoots,omitempty"`
	ExtraScratchRoots    []string         `json:"extraScratchRoots,omitempty"`
	ReadOnlyRoots        []string         `json:"readOnlyRoots,omitempty"`
	ExtraReadOnlyRoots   []string         `json:"extraReadOnlyRoots,omitempty"`
	ProtectedDaemonRoots []string         `json:"protectedDaemonRoots,omitempty"`
	FSReadScopes         []string         `json:"fsReadScopes,omitempty"`
	FSWriteScopes        []string         `json:"fsWriteScopes,omitempty"`
	NetAllow             []string         `json:"netAllow,omitempty"`
	ProjectReadOnly      bool             `json:"projectReadOnly,omitempty"`
	AccessMode           string           `json:"accessMode"` // "ask" | "auto" | "full"
	Rules                []PermissionRule `json:"rules,omitempty"`
	CallGrants           []PermissionRule `json:"callGrants,omitempty"`
	ControlPort          int              `json:"controlPort,omitempty"`
	HarnessAssistant             bool             `json:"harnessAssistant,omitempty"`
	AllowedCLIExe                string           `json:"allowedCliExe,omitempty"`
	AllowedLoopbackPorts         []int            `json:"allowedLoopbackPorts,omitempty"`
	BlockedLoopbackPorts         []int            `json:"blockedLoopbackPorts,omitempty"`
	SensitiveDaemonReadPolicy    string           `json:"sensitiveDaemonReadPolicy,omitempty"`
	ShellPipeToInterpreterPolicy string           `json:"shellPipeToInterpreterPolicy,omitempty"`
	// PreApprovedScript is set ONLY for the exact top-level bash script already
	// approved pre-tool by sessionActor so ExecShell does not double-prompt on
	// VerdictAsk (VerdictDeny and all runtime hooks still apply). Stripped in
	// SnapshotSpec() so child run_code / sub-shells never inherit it.
	PreApprovedScript string `json:"preApprovedScript,omitempty"`
}

// MidExecApprovalReq carries a mid-execution capability prompt from a running
// unish or run_code invocation up to the daemon session actor.
type MidExecApprovalReq struct {
	Capability           string          `json:"capability"` // "exec" | "fs_read" | "fs_write" | "net"
	Target               string          `json:"target"`
	Reason               string          `json:"reason,omitempty"`
	Risk                 string          `json:"risk,omitempty"`       // "low" | "medium" | "high"
	AccessMode           string          `json:"accessMode,omitempty"` // "ask" | "auto" | "full"
	GuardKind            string          `json:"guardKind,omitempty"`  // "" | "sensitive_daemon_read" | "shell_pipe_to_interpreter"
	SensitiveDaemonGuard bool            `json:"sensitiveDaemonGuard,omitempty"`
	ShellPipeGuard       bool            `json:"shellPipeGuard,omitempty"`
	ProposedRule         *PermissionRule `json:"proposedRule,omitempty"`
	CanAllowSession      bool            `json:"canAllowSession"`
	CanAllowAlways       bool            `json:"canAllowAlways"`
}

// MidExecApprovalResp returns the user's approval decision back to the blocked
// runtime capability hook.
type MidExecApprovalResp struct {
	Decision    string          `json:"decision"` // "once" | "session" | "always" | "deny"
	GrantedRule *PermissionRule `json:"grantedRule,omitempty"`
}

// MidExecApprover blocks until the user responds to req or ctx is cancelled.
type MidExecApprover func(ctx context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error)

// PolicyRuntime wraps a live *unish.Jail and PolicyCapabilityHook shared by
// in-process unish sessions and QuickJS run_code runtimes.
type PolicyRuntime struct {
	spec                 RuntimeJailSpec
	jail                 *unish.Jail
	preApprovedConsumed  bool
	hook                 *PolicyCapabilityHook
	approver             MidExecApprover
	apprMu               sync.Mutex
	rulesMu              sync.RWMutex
	liveRules            []PermissionRule
	onceGrants           map[string]bool
	writableRoots        []string
	readableRoots        []string
	extraRoots           []string
	extraScratchRoots    []string
	extraReadOnlyRoots   []string
	protectedDaemonRoots []string
	allowedLoopbackPorts map[int]bool
	blockedLoopbackPorts map[int]bool
}

// PolicyCapabilityHook implements unish.CapabilityHook with full argv-aware
// OpExec inspection, PermissionRule matching (Deny > Allow), protected workspace
// subpaths, and serialized interactive mid-execution approvals.
type PolicyCapabilityHook struct {
	rt *PolicyRuntime
}

// NewPolicyRuntime constructs a live PolicyRuntime from spec, env, and approver.
func NewPolicyRuntime(spec RuntimeJailSpec, env []string, approver MidExecApprover) (*PolicyRuntime, error) {
	mode := strings.ToLower(strings.TrimSpace(spec.AccessMode))
	switch mode {
	case "ask", "auto", "full":
	default:
		mode = "auto"
	}
	spec.AccessMode = mode

	if spec.Workspace != "" {
		spec.Workspace = normalizePlatformPath(spec.Workspace)
		if abs, err := filepath.Abs(spec.Workspace); err == nil {
			spec.Workspace = abs
		}
	}
	if spec.BrainDir != "" {
		spec.BrainDir = normalizePlatformPath(spec.BrainDir)
		if abs, err := filepath.Abs(spec.BrainDir); err == nil {
			spec.BrainDir = abs
		}
	}
	if spec.TmpDir == "" && spec.BrainDir != "" {
		spec.TmpDir = filepath.Join(spec.BrainDir, "tmp")
	}
	if spec.TmpDir != "" {
		spec.TmpDir = normalizePlatformPath(spec.TmpDir)
		if abs, err := filepath.Abs(spec.TmpDir); err == nil {
			spec.TmpDir = abs
		}
		_ = os.MkdirAll(spec.TmpDir, 0o755)
	}
	if spec.AllowedCLIExe != "" {
		spec.AllowedCLIExe = normalizePlatformPath(strings.TrimSpace(spec.AllowedCLIExe))
		if abs, err := filepath.Abs(spec.AllowedCLIExe); err == nil {
			spec.AllowedCLIExe = abs
		}
		spec.AllowedCLIExe = filepath.Clean(spec.AllowedCLIExe)
	}

	combinedRules := make([]PermissionRule, 0, len(spec.Rules)+len(spec.CallGrants))
	combinedRules = append(combinedRules, spec.Rules...)
	combinedRules = append(combinedRules, spec.CallGrants...)

	rt := &PolicyRuntime{
		spec:                 spec,
		approver:             approver,
		liveRules:            combinedRules,
		onceGrants:           make(map[string]bool),
		allowedLoopbackPorts: make(map[int]bool),
		blockedLoopbackPorts: make(map[int]bool),
	}
	for _, p := range spec.BlockedLoopbackPorts {
		if p > 0 {
			rt.blockedLoopbackPorts[p] = true
		}
	}
	for _, p := range spec.AllowedLoopbackPorts {
		if p > 0 && p != spec.ControlPort && !rt.blockedLoopbackPorts[p] {
			rt.allowedLoopbackPorts[p] = true
		}
	}

	var roots []string
	var roRoots []string
	var writableRoots []string

	addUnique := func(dst *[]string, p string) {
		p = strings.Trim(strings.TrimSpace(p), `"`)
		if runtime.GOOS == "windows" && strings.HasPrefix(p, `\\?\`) && !strings.HasPrefix(strings.ToUpper(p), `\\?\UNC\`) {
			p = p[4:]
		}
		p = normalizePlatformPath(p)
		if p == "" {
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		for _, cur := range *dst {
			if sameCleanOSPath(cur, p) {
				return
			}
		}
		*dst = append(*dst, p)
	}

	addRootAndCanon := func(dst *[]string, p string, skipBroad bool) {
		if strings.TrimSpace(p) == "" {
			return
		}
		addUnique(dst, p)
		if c, err := canonicalOrParent(p); err == nil && c != "" {
			if !skipBroad || !isBroadSystemDir(c) {
				addUnique(dst, c)
			}
		}
	}

	if spec.ProjectReadOnly {
		addRootAndCanon(&roRoots, spec.Workspace, false)
	} else {
		addRootAndCanon(&roots, spec.Workspace, false)
		addRootAndCanon(&writableRoots, spec.Workspace, false)
	}
	var extraRoots []string
	for _, er := range spec.ExtraRoots {
		addRootAndCanon(&roots, er, false)
		addRootAndCanon(&writableRoots, er, false)
		addRootAndCanon(&extraRoots, er, false)
	}
	rt.extraRoots = extraRoots
	var extraScratchRoots []string
	for _, sr := range spec.ExtraScratchRoots {
		addRootAndCanon(&roots, sr, false)
		addRootAndCanon(&writableRoots, sr, false)
		addRootAndCanon(&extraScratchRoots, sr, false)
	}
	rt.extraScratchRoots = extraScratchRoots
	if spec.BrainDir != "" {
		addRootAndCanon(&roots, spec.BrainDir, false)
		addRootAndCanon(&writableRoots, spec.BrainDir, false)
	}
	if spec.TmpDir != "" {
		addRootAndCanon(&roots, spec.TmpDir, false)
		addRootAndCanon(&writableRoots, spec.TmpDir, false)
	}
	var extraRORoots []string
	for _, ror := range spec.ReadOnlyRoots {
		addRootAndCanon(&roRoots, ror, false)
	}
	for _, eror := range spec.ExtraReadOnlyRoots {
		addRootAndCanon(&roRoots, eror, false)
		addRootAndCanon(&extraRORoots, eror, false)
	}
	rt.extraReadOnlyRoots = extraRORoots

	var daemonRoots []string
	for _, dr := range spec.ProtectedDaemonRoots {
		// Register into process-global protectedDaemonRoots so OpExec in child
		// --runner / --sh-c / --js processes enforces custom --data-dir roots.
		RegisterProtectedDaemonRoot(dr)
		addRootAndCanon(&daemonRoots, dr, false)
	}
	for _, dr := range ProtectedDaemonRoots() {
		addRootAndCanon(&daemonRoots, dr, false)
	}
	rt.protectedDaemonRoots = daemonRoots
	rt.spec.ProtectedDaemonRoots = append([]string(nil), daemonRoots...)

	jailed := mode != "full"
	if jailed {
		homeDir, _ := os.UserHomeDir()
		excludes := []string{spec.Workspace, homeDir, os.TempDir()}
		for _, sysRoot := range unishcli.SystemReadOnlyRoots(env, excludes...) {
			addCandidate := func(cand string, skipBroad bool) {
				if cand == "" || (skipBroad && isBroadSystemDir(cand)) {
					return
				}
				for _, wr := range writableRoots {
					if isUnderCleanOSPath(wr, cand) {
						return
					}
				}
				addUnique(&roRoots, cand)
			}
			addCandidate(sysRoot, false)
			if c, err := canonicalOrParent(sysRoot); err == nil && c != "" {
				addCandidate(c, true)
			}
		}
	}
	rt.writableRoots = writableRoots
	readable := make([]string, 0, len(roots)+len(roRoots))
	readable = append(readable, roots...)
	readable = append(readable, roRoots...)
	rt.readableRoots = readable

	var pathRules []unish.PathRule
	writeOps := []unish.AccessOp{unish.OpWrite, unish.OpDelete, unish.OpLink}
	// Hard-deny all mutations under ExtraReadOnlyRoots in ALL access modes (including "full").
	for _, eror := range extraRORoots {
		erSlash := strings.TrimRight(filepath.ToSlash(eror), "/")
		if erSlash == "" {
			continue
		}
		pathRules = append(pathRules,
			unish.PathRule{
				Pattern:  erSlash,
				Ops:      writeOps,
				Decision: unish.DecisionDeny,
				Reason:   "write not allowed in read-only root",
			},
			unish.PathRule{
				Pattern:  erSlash + "/**",
				Ops:      writeOps,
				Decision: unish.DecisionDeny,
				Reason:   "write not allowed in read-only root",
			},
		)
	}
	if jailed && spec.Workspace != "" {
		ws := filepath.ToSlash(spec.Workspace)
		// Omit OpStat from workspace-internal protected path rules so `ls -la` or
		// `[ -f .env ]` in the workspace root never triggers spurious stat prompts;
		// content reads (OpRead), directory listings/chdir (OpList, OpChdir), and all
		// mutations (OpWrite, OpDelete, OpLink) still require approval.
		contentFSOps := []unish.AccessOp{unish.OpRead, unish.OpWrite, unish.OpDelete, unish.OpList, unish.OpChdir, unish.OpLink}
		pathRules = append(pathRules,
			unish.PathRule{
				Pattern:  ws + "/.git/hooks/**",
				Ops:      contentFSOps,
				Decision: unish.DecisionAsk,
				Reason:   "Git repository hooks (.git/hooks) can execute arbitrary commands on git operations",
			},
			unish.PathRule{
				Pattern:  ws + "/.git/hooks",
				Ops:      contentFSOps,
				Decision: unish.DecisionAsk,
				Reason:   "Git repository hooks (.git/hooks) can execute arbitrary commands on git operations",
			},
			unish.PathRule{
				Pattern:  ws + "/.git/config",
				Ops:      contentFSOps,
				Decision: unish.DecisionAsk,
				Reason:   "Git repository configuration (.git/config) controls remotes, credentials, and hooks",
			},
			unish.PathRule{
				Pattern:  ws + "/.indirect/**",
				Ops:      contentFSOps,
				Decision: unish.DecisionAsk,
				Reason:   "Accessing .indirect configuration requires approval",
			},
			unish.PathRule{
				Pattern:  ws + "/.indirect",
				Ops:      contentFSOps,
				Decision: unish.DecisionAsk,
				Reason:   "Accessing .indirect configuration requires approval",
			},
			unish.PathRule{
				Pattern:  ws + "/.vscode/tasks.json",
				Ops:      writeOps,
				Decision: unish.DecisionAsk,
				Reason:   "Modifying IDE workspace execution settings (.vscode/tasks.json) requires approval",
			},
			unish.PathRule{
				Pattern:  ws + "/.vscode/launch.json",
				Ops:      writeOps,
				Decision: unish.DecisionAsk,
				Reason:   "Modifying IDE workspace execution settings (.vscode/launch.json) requires approval",
			},
			unish.PathRule{
				Pattern:  ws + "/.vscode/settings.json",
				Ops:      writeOps,
				Decision: unish.DecisionAsk,
				Reason:   "Modifying IDE workspace execution settings (.vscode/settings.json) requires approval",
			},
			unish.PathRule{
				Pattern:  ws + "/.env",
				Ops:      contentFSOps,
				Decision: unish.DecisionAsk,
				Reason:   "Accessing environment secret file \".env\" requires approval",
			},
			unish.PathRule{
				Pattern:  ws + "/.env.*",
				Ops:      contentFSOps,
				Decision: unish.DecisionAsk,
				Reason:   "Accessing environment secret file requires approval",
			},
		)
	}

	var netRules []unish.NetRule
	// Always block the runner loopback IPC control port in ALL access modes so a
	// child script can never forge approval replies or disrupt daemon-runner IPC.
	if spec.ControlPort > 0 {
		netRules = append(netRules,
			unish.NetRule{
				CIDR:     "127.0.0.0/8",
				Ports:    []int{spec.ControlPort},
				Decision: unish.DecisionDeny,
				Reason:   "runner control port is restricted",
			},
			unish.NetRule{
				CIDR:     "::1/128",
				Ports:    []int{spec.ControlPort},
				Decision: unish.DecisionDeny,
				Reason:   "runner control port is restricted",
			},
			unish.NetRule{
				HostPattern: "localhost",
				Ports:       []int{spec.ControlPort},
				Decision:    unish.DecisionDeny,
				Reason:      "runner control port is restricted",
			},
			unish.NetRule{
				CIDR:     "0.0.0.0/32",
				Ports:    []int{spec.ControlPort},
				Decision: unish.DecisionDeny,
				Reason:   "runner control port is restricted",
			},
			unish.NetRule{
				CIDR:     "::/128",
				Ports:    []int{spec.ControlPort},
				Decision: unish.DecisionDeny,
				Reason:   "runner control port is restricted",
			},
		)
	}
	// Always block explicitly listed loopback ports (such as the local daemon
	// admin IPC port in normal sessions) in ALL access modes.
	for _, bp := range spec.BlockedLoopbackPorts {
		if bp <= 0 {
			continue
		}
		netRules = append(netRules,
			unish.NetRule{
				CIDR:     "127.0.0.0/8",
				Ports:    []int{bp},
				Decision: unish.DecisionDeny,
				Reason:   "daemon admin IPC port is restricted",
			},
			unish.NetRule{
				CIDR:     "::1/128",
				Ports:    []int{bp},
				Decision: unish.DecisionDeny,
				Reason:   "daemon admin IPC port is restricted",
			},
			unish.NetRule{
				HostPattern: "localhost",
				Ports:       []int{bp},
				Decision:    unish.DecisionDeny,
				Reason:      "daemon admin IPC port is restricted",
			},
			unish.NetRule{
				CIDR:     "0.0.0.0/32",
				Ports:    []int{bp},
				Decision: unish.DecisionDeny,
				Reason:   "daemon admin IPC port is restricted",
			},
			unish.NetRule{
				CIDR:     "::/128",
				Ports:    []int{bp},
				Decision: unish.DecisionDeny,
				Reason:   "daemon admin IPC port is restricted",
			},
		)
	}
	// Always block cloud instance metadata endpoints against SSRF.
	netRules = append(netRules,
		unish.NetRule{
			CIDR:     "169.254.169.254/32",
			Decision: unish.DecisionDeny,
			Reason:   "cloud metadata endpoint is blocked",
		},
		unish.NetRule{
			CIDR:     "fd00:ec2::254/128",
			Decision: unish.DecisionDeny,
			Reason:   "cloud metadata endpoint is blocked",
		},
		unish.NetRule{
			CIDR:     "100.100.100.200/32",
			Decision: unish.DecisionDeny,
			Reason:   "cloud metadata endpoint is blocked",
		},
		unish.NetRule{
			HostPattern: "metadata.google.internal",
			Decision:    unish.DecisionDeny,
			Reason:      "cloud metadata endpoint is blocked",
		},
		unish.NetRule{
			HostPattern: "metadata.google.internal.",
			Decision:    unish.DecisionDeny,
			Reason:      "cloud metadata endpoint is blocked",
		},
	)
	// Honor daemon-populated AllowedLoopbackPorts strictly for 127.0.0.1 / ::1 / localhost
	// (never overriding ControlPort or BlockedLoopbackPorts).
	for _, ap := range spec.AllowedLoopbackPorts {
		if ap <= 0 || ap == spec.ControlPort || rt.blockedLoopbackPorts[ap] {
			continue
		}
		netRules = append(netRules,
			unish.NetRule{
				CIDR:     "127.0.0.1/32",
				Ports:    []int{ap},
				Decision: unish.DecisionAllow,
			},
			unish.NetRule{
				CIDR:     "::1/128",
				Ports:    []int{ap},
				Decision: unish.DecisionAllow,
			},
			unish.NetRule{
				HostPattern: "localhost",
				Ports:       []int{ap},
				Decision:    unish.DecisionAllow,
			},
		)
	}

	var cfg unish.JailConfig
	if jailed {
		readOnlyWrite := unish.DecisionAsk
		if spec.ProjectReadOnly {
			readOnlyWrite = unish.DecisionDeny
		}
		cfg = unish.JailConfig{
			Roots:               roots,
			ReadOnlyRoots:       roRoots,
			Rules:               pathRules,
			OutsideAction:       unish.DecisionAsk,
			ReadOnlyWriteAction: readOnlyWrite,
			Net: unish.NetPolicy{
				Default:         unish.DecisionAsk,
				AllowLoopback:   true,
				BlockPrivateLAN: true,
				AllowListen:     unish.DecisionAsk,
				Rules:           netRules,
			},
			Exec: unish.ExecPolicy{
				Mode: unish.ExecAsk,
			},
			Proc: unish.ProcPolicy{
				Mode: unish.ProcOwnSessionOnly,
			},
			Approver: rt.jailApprover,
		}
	} else {
		readOnlyWrite := unish.DecisionAllow
		if spec.ProjectReadOnly {
			readOnlyWrite = unish.DecisionDeny
		}
		cfg = unish.JailConfig{
			Roots:               roots,
			ReadOnlyRoots:       roRoots,
			Rules:               pathRules,
			OutsideAction:       unish.DecisionAllow,
			ReadOnlyWriteAction: readOnlyWrite,
			Net: unish.NetPolicy{
				Default:         unish.DecisionAllow,
				AllowLoopback:   true,
				BlockPrivateLAN: false,
				AllowListen:     unish.DecisionAllow,
				Rules:           netRules,
			},
			Exec: unish.ExecPolicy{
				Mode: unish.ExecAllowAll,
			},
			Proc: unish.ProcPolicy{
				Mode: unish.ProcAllowAll,
			},
			Approver: rt.jailApprover,
		}
	}

	jail, err := unish.NewJail(cfg)
	if err != nil {
		return nil, err
	}
	rt.jail = jail
	rt.hook = &PolicyCapabilityHook{rt: rt}
	return rt, nil
}

// TmpDir returns the isolated session temporary directory configured for rt.
func (rt *PolicyRuntime) TmpDir() string {
	if rt == nil {
		return ""
	}
	return rt.spec.TmpDir
}

// Jail returns the underlying *unish.Jail.
func (rt *PolicyRuntime) Jail() *unish.Jail {
	if rt == nil {
		return nil
	}
	return rt.jail
}

// Hook returns the PolicyCapabilityHook implementing unish.CapabilityHook.
func (rt *PolicyRuntime) Hook() *PolicyCapabilityHook {
	if rt == nil {
		return nil
	}
	return rt.hook
}

func (rt *PolicyRuntime) effectiveRules() []PermissionRule {
	rt.rulesMu.RLock()
	defer rt.rulesMu.RUnlock()
	cp := make([]PermissionRule, len(rt.liveRules))
	copy(cp, rt.liveRules)
	return cp
}

func (rt *PolicyRuntime) hasOnceGrant(capKind, target string) bool {
	key := capKind + "|" + normalizeOnceKey(capKind, target)
	rt.rulesMu.RLock()
	defer rt.rulesMu.RUnlock()
	return rt.onceGrants[key]
}

func (rt *PolicyRuntime) recordOnceGrant(capKind, target string) {
	key := capKind + "|" + normalizeOnceKey(capKind, target)
	rt.rulesMu.Lock()
	rt.onceGrants[key] = true
	rt.rulesMu.Unlock()
}

func normalizeOnceKey(capKind, target string) string {
	switch capKind {
	case "fs_read", "fs_write":
		target = normalizePlatformPath(target)
		if c, err := canonicalOrParent(target); err == nil {
			target = c
		}
		s := filepath.ToSlash(filepath.Clean(target))
		if runtime.GOOS == "windows" {
			s = strings.ToLower(s)
		}
		return s
	case "net":
		h, _ := splitHostPortLoose(strings.ToLower(strings.TrimSpace(target)))
		if h != "" {
			return h
		}
		return strings.ToLower(strings.TrimSpace(target))
	default:
		return normalizeExecString(target)
	}
}

func (rt *PolicyRuntime) recordPersistentGrant(r *PermissionRule) {
	if r == nil {
		return
	}
	rt.rulesMu.Lock()
	defer rt.rulesMu.Unlock()
	if updated, changed := UpsertPermissionRule(rt.liveRules, *r); changed {
		rt.liveRules = updated
	}
}

func (rt *PolicyRuntime) isInsideWritableRoot(p string) bool {
	if p == "" {
		return false
	}
	canon, err := canonicalOrParent(p)
	if err != nil {
		canon = filepath.Clean(p)
	}
	for _, wr := range rt.writableRoots {
		wCanon, werr := canonicalOrParent(wr)
		if werr != nil {
			wCanon = filepath.Clean(wr)
		}
		if isUnderCleanOSPath(wCanon, canon) {
			return true
		}
	}
	return false
}

func (rt *PolicyRuntime) isUnderReadOnlyProject(p string) bool {
	if !rt.spec.ProjectReadOnly || p == "" {
		return false
	}
	canon, err := canonicalOrParent(p)
	if err != nil {
		canon = filepath.Clean(p)
	}
	if rt.spec.BrainDir != "" {
		bCanon, berr := canonicalOrParent(rt.spec.BrainDir)
		if berr != nil {
			bCanon = filepath.Clean(rt.spec.BrainDir)
		}
		if isUnderCleanOSPath(bCanon, canon) {
			return false
		}
	}
	if rt.spec.TmpDir != "" {
		tCanon, terr := canonicalOrParent(rt.spec.TmpDir)
		if terr != nil {
			tCanon = filepath.Clean(rt.spec.TmpDir)
		}
		if isUnderCleanOSPath(tCanon, canon) {
			return false
		}
	}
	for _, sr := range rt.extraScratchRoots {
		if isUnderCleanOSPath(sr, canon) {
			return false
		}
	}
	if rt.spec.Workspace != "" {
		wsCanon, werr := canonicalOrParent(rt.spec.Workspace)
		if werr != nil {
			wsCanon = filepath.Clean(rt.spec.Workspace)
		}
		if isUnderCleanOSPath(wsCanon, canon) {
			return true
		}
	}
	for _, ror := range rt.spec.ReadOnlyRoots {
		rorCanon, rerr := canonicalOrParent(ror)
		if rerr != nil {
			rorCanon = filepath.Clean(ror)
		}
		if isUnderCleanOSPath(rorCanon, canon) {
			return true
		}
	}
	return false
}

func (rt *PolicyRuntime) isUnderExtraReadOnlyRoot(p string) bool {
	if len(rt.extraReadOnlyRoots) == 0 || strings.TrimSpace(p) == "" {
		return false
	}
	cleanP := filepath.Clean(p)
	canon, err := canonicalOrParent(p)
	if err != nil {
		canon = cleanP
	}
	for _, eror := range rt.extraReadOnlyRoots {
		if isUnderCleanOSPath(eror, cleanP) || isUnderCleanOSPath(eror, canon) {
			return true
		}
	}
	return false
}

func (rt *PolicyRuntime) isExtraReadOnlyEscape(lexAbs, tCanon string) bool {
	if len(rt.extraReadOnlyRoots) == 0 || lexAbs == "" {
		return false
	}
	lexIn := false
	canonIn := false
	for _, eror := range rt.extraReadOnlyRoots {
		if isUnderCleanOSPath(eror, lexAbs) {
			lexIn = true
		}
		if tCanon != "" && isUnderCleanOSPath(eror, tCanon) {
			canonIn = true
		}
	}
	return lexIn && !canonIn
}

func (rt *PolicyRuntime) isScratchEscape(lexAbs, tCanon string) bool {
	if len(rt.extraScratchRoots) == 0 || lexAbs == "" {
		return false
	}
	lexIn := false
	canonIn := false
	for _, sr := range rt.extraScratchRoots {
		if isUnderCleanOSPath(sr, lexAbs) {
			lexIn = true
		}
		if tCanon != "" && isUnderCleanOSPath(sr, tCanon) {
			canonIn = true
		}
	}
	return lexIn && !canonIn
}

func (rt *PolicyRuntime) isUnderBrainOrTmp(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	canon, err := canonicalOrParent(p)
	if err != nil {
		canon = filepath.Clean(normalizePlatformPath(p))
	}
	for _, root := range []string{rt.spec.BrainDir, rt.spec.TmpDir} {
		if strings.TrimSpace(root) == "" {
			continue
		}
		rCanon, rerr := canonicalOrParent(root)
		if rerr != nil {
			rCanon = filepath.Clean(root)
		}
		if isUnderCleanOSPath(rCanon, canon) {
			return true
		}
	}
	for _, sr := range rt.extraScratchRoots {
		if isUnderCleanOSPath(sr, canon) {
			return true
		}
	}
	return false
}

func (rt *PolicyRuntime) isLexicallyUnderBrainOrTmp(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	roots := make([]string, 0, 2+len(rt.spec.ExtraScratchRoots)+len(rt.extraScratchRoots))
	if strings.TrimSpace(rt.spec.BrainDir) != "" {
		roots = append(roots, rt.spec.BrainDir)
	}
	if strings.TrimSpace(rt.spec.TmpDir) != "" {
		roots = append(roots, rt.spec.TmpDir)
	}
	roots = append(roots, rt.spec.ExtraScratchRoots...)
	roots = append(roots, rt.extraScratchRoots...)
	return isLexicallyUnderRoots(p, roots...)
}

func (rt *PolicyRuntime) isLexicallyUnderExtraReadOnlyRoot(p string) bool {
	if len(rt.extraReadOnlyRoots) == 0 || strings.TrimSpace(p) == "" {
		return false
	}
	return isLexicallyUnderRoots(p, rt.extraReadOnlyRoots...)
}

func (rt *PolicyRuntime) isUnderExtraRoot(p string) bool {
	if len(rt.extraRoots) == 0 || strings.TrimSpace(p) == "" {
		return false
	}
	for _, er := range rt.extraRoots {
		if isUnderCleanOSPath(er, p) {
			return true
		}
	}
	return false
}

func (rt *PolicyRuntime) isLexicallyUnderExtraRoot(p string) bool {
	if len(rt.spec.ExtraRoots) == 0 && len(rt.extraRoots) == 0 {
		return false
	}
	if strings.TrimSpace(p) == "" {
		return false
	}
	roots := make([]string, 0, len(rt.spec.ExtraRoots)+len(rt.extraRoots))
	roots = append(roots, rt.spec.ExtraRoots...)
	roots = append(roots, rt.extraRoots...)
	return isLexicallyUnderRoots(p, roots...)
}

// isHardBlockedDaemonSecretTarget enforces IsHardBlockedDaemonSecretPath BEFORE
// any ExtraRoots / ReadOnlyExtraRoots / brain allowances so credential, vault,
// key, admin-ipc.json, and slot config.json files are NEVER reachable even in
// HarnessAssistant or "full" mode. Normal sessions targeting workspace certs
// outside ExtraRoots retain their existing approval behavior.
func (rt *PolicyRuntime) isHardBlockedDaemonSecretTarget(lexAbs, tCanon string) bool {
	if isAdminIPCFilePath(lexAbs) || isAdminIPCFilePath(tCanon) {
		return true
	}
	isHard := (lexAbs != "" && IsHardBlockedDaemonSecretPathWithRoots(lexAbs, rt.protectedDaemonRoots)) ||
		(tCanon != "" && IsHardBlockedDaemonSecretPathWithRoots(tCanon, rt.protectedDaemonRoots))
	if !isHard {
		return false
	}
	if rt.spec.HarnessAssistant {
		return true
	}
	if rt.isUnderExtraRoot(tCanon) || rt.isLexicallyUnderExtraRoot(lexAbs) ||
		rt.isUnderExtraReadOnlyRoot(tCanon) || rt.isLexicallyUnderExtraReadOnlyRoot(lexAbs) ||
		rt.isUnderBrainOrTmp(tCanon) || rt.isLexicallyUnderBrainOrTmp(lexAbs) {
		return true
	}
	return false
}

func isStrictLoopbackHost(host string) bool {
	h := strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	return h == "127.0.0.1" || h == "::1" || h == "localhost"
}

func (rt *PolicyRuntime) isBlockedLoopbackPort(port int) bool {
	return port > 0 && (port == rt.spec.ControlPort || rt.blockedLoopbackPorts[port])
}

func (rt *PolicyRuntime) isAllowedLoopbackPort(host string, port int, resolvedIP string) bool {
	if port <= 0 || !rt.allowedLoopbackPorts[port] || rt.isBlockedLoopbackPort(port) {
		return false
	}
	if strings.TrimSpace(host) == "" && strings.TrimSpace(resolvedIP) == "" {
		return false
	}
	if strings.TrimSpace(host) != "" && !isStrictLoopbackHost(host) {
		return false
	}
	if strings.TrimSpace(resolvedIP) != "" && !isStrictLoopbackHost(resolvedIP) {
		return false
	}
	return true
}

func isHarnessAdminEnvKey(k string) bool {
	switch strings.ToUpper(strings.TrimSpace(k)) {
	case "INDIRECT_BIN", "INDIRECT_DATA_DIR", "INDIRECT_ROOT_DIR",
		"INDIRECT_ADMIN_IPC_ADDR", "INDIRECT_ADMIN_IPC_TOKEN":
		return true
	}
	return false
}

// isSensitiveDaemonTarget reports whether lexAbs or tCanon touches protected
// daemon state outside the session's brain/tmp dir and extraReadOnlyRoots
// (<daemonRoot>/mcp/). Exemption requires BOTH lexical path and canonical
// target inside brain/tmp or extraReadOnlyRoots (or HarnessAssistant ExtraRoots)
// so symlinks placed at sensitive daemon paths cannot bypass daemon protection.
func (rt *PolicyRuntime) isSensitiveDaemonTarget(lexAbs, tCanon string) bool {
	if rt.isHardBlockedDaemonSecretTarget(lexAbs, tCanon) {
		return true
	}
	inBrainBoth := tCanon != "" && lexAbs != "" && rt.isUnderBrainOrTmp(tCanon) && rt.isLexicallyUnderBrainOrTmp(lexAbs)
	inExtraROBoth := tCanon != "" && lexAbs != "" && rt.isUnderExtraReadOnlyRoot(tCanon) && rt.isLexicallyUnderExtraReadOnlyRoot(lexAbs)
	inHarnessExtraBoth := rt.spec.HarnessAssistant && tCanon != "" && lexAbs != "" && rt.isUnderExtraRoot(tCanon) && rt.isLexicallyUnderExtraRoot(lexAbs)
	if inBrainBoth || inExtraROBoth || inHarnessExtraBoth {
		return false
	}
	if lexAbs != "" && IsSensitiveDaemonPathWithRoots(lexAbs, rt.protectedDaemonRoots) {
		return true
	}
	if tCanon != "" && IsSensitiveDaemonPathWithRoots(tCanon, rt.protectedDaemonRoots) {
		return true
	}
	return false
}

// hasSensitiveReadCallGrant reports whether a one-time CallGrant or onceGrant
// authorizes reading a sensitive daemon path. Durable session/global rules are
// intentionally ignored.
func (rt *PolicyRuntime) hasSensitiveReadCallGrant(lexAbs, tCanon string) bool {
	for _, candidate := range []string{tCanon, lexAbs} {
		if candidate == "" {
			continue
		}
		if rt.hasOnceGrant("fs_read", candidate) {
			return true
		}
		if len(rt.spec.CallGrants) > 0 {
			if eff, _ := MatchRules(rt.spec.CallGrants, "fs_read", candidate, rt.spec.Workspace); eff == "allow" {
				return true
			}
		}
	}
	return false
}

func (rt *PolicyRuntime) promptUser(ctx context.Context, req MidExecApprovalReq) (bool, error) {
	resolvedLex, resolvedCanon, _ := rt.resolveTargetPaths(req.Target, rt.spec.Workspace)
	sensitiveRead := NormalizeGuardPolicy(rt.spec.SensitiveDaemonReadPolicy) != "allow" &&
		(req.GuardKind == GuardKindSensitiveDaemonRead ||
			req.SensitiveDaemonGuard ||
			(req.Capability == "fs_read" && (rt.isSensitiveDaemonTarget(req.Target, req.Target) || rt.isSensitiveDaemonTarget(resolvedLex, resolvedCanon))))
	pipeGuard := NormalizeGuardPolicy(rt.spec.ShellPipeToInterpreterPolicy) != "allow" &&
		(req.GuardKind == GuardKindShellPipeToInterpreter || req.ShellPipeGuard)
	noRuleBypass := sensitiveRead || pipeGuard
	if rt.hasOnceGrant(req.Capability, req.Target) {
		return true, nil
	}
	rt.apprMu.Lock()
	defer rt.apprMu.Unlock()

	// Re-check live rules and onceGrants after acquiring serialization lock in
	// case an earlier concurrent check in the same pipeline just granted access!
	if rt.hasOnceGrant(req.Capability, req.Target) {
		return true, nil
	}
	liveRules := rt.effectiveRules()
	if eff, _ := MatchRules(liveRules, req.Capability, req.Target, rt.spec.Workspace); eff == "deny" {
		return false, nil
	} else if eff == "allow" && !noRuleBypass {
		if req.Capability == "fs_read" || req.Capability == "fs_write" {
			prot, _ := rt.checkProtectedWorkspaceTarget(resolvedLex, resolvedCanon, req.Capability == "fs_write")
			if allowsPathByRule(liveRules, req.Capability, req.Target, rt.spec.Workspace, prot) {
				return true, nil
			}
		} else {
			return true, nil
		}
	}

	if rt.approver == nil {
		return false, nil
	}
	resp, err := rt.approver(ctx, req)
	if err != nil {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(resp.Decision)) {
	case "once":
		rt.recordOnceGrant(req.Capability, req.Target)
		return true, nil
	case "session", "always":
		if !noRuleBypass && (req.CanAllowSession || req.CanAllowAlways) {
			if resp.GrantedRule != nil {
				rt.recordPersistentGrant(resp.GrantedRule)
			} else if req.ProposedRule != nil {
				rt.recordPersistentGrant(req.ProposedRule)
			}
		}
		rt.recordOnceGrant(req.Capability, req.Target)
		return true, nil
	default:
		return false, nil
	}
}

func (rt *PolicyRuntime) resolveTargetPaths(rawTarget, workDir string) (lexAbs, tCanon string, canonDiffers bool) {
	p := normalizePlatformPath(strings.TrimSpace(rawTarget))
	if p == "" {
		return "", "", false
	}
	if !filepath.IsAbs(p) {
		base := normalizePlatformPath(nonEmptyStr(workDir, rt.spec.Workspace))
		if base != "" {
			// Join without cleaning away wildcard/.. segments before canonicalOrParent inspects p.
			p = strings.TrimRight(base, `/\`) + string(filepath.Separator) + strings.TrimLeft(p, `/\`)
		}
	}
	lexAbs = filepath.Clean(p)
	if c, err := canonicalOrParent(p); err == nil && c != "" {
		tCanon = filepath.Clean(c)
	} else {
		tCanon = ""
	}
	return lexAbs, tCanon, tCanon != "" && !sameCleanOSPath(lexAbs, tCanon)
}

func (rt *PolicyRuntime) isPathInWorkspace(p string) bool {
	if rt.spec.Workspace == "" || p == "" {
		return false
	}
	wsLex := filepath.Clean(rt.spec.Workspace)
	if isUnderCleanOSPath(wsLex, p) {
		return true
	}
	if wsCanon, err := canonicalOrParent(rt.spec.Workspace); err == nil && wsCanon != "" {
		if isUnderCleanOSPath(wsCanon, p) {
			return true
		}
	}
	return false
}

func (rt *PolicyRuntime) isWorkspaceParentDir(p string) bool {
	if rt.spec.Workspace == "" || p == "" {
		return false
	}
	wsCanon, err := canonicalOrParent(rt.spec.Workspace)
	if err != nil || wsCanon == "" {
		wsCanon = filepath.Clean(rt.spec.Workspace)
	}
	parent := filepath.Dir(wsCanon)
	if sameCleanOSPath(parent, wsCanon) {
		return false
	}
	return sameCleanOSPath(p, parent)
}

func (rt *PolicyRuntime) isSafeWorkspaceEnvTemplate(lexAbs, tCanon string) bool {
	if rt.spec.Workspace == "" || lexAbs == "" || tCanon == "" {
		return false
	}
	wsCanon, err := canonicalOrParent(rt.spec.Workspace)
	if err != nil || wsCanon == "" {
		return false
	}
	if !rt.isPathInWorkspace(lexAbs) || !isUnderCleanOSPath(wsCanon, tCanon) {
		return false
	}
	return IsSafeEnvTemplateName(filepath.Base(lexAbs)) && IsSafeEnvTemplateName(filepath.Base(tCanon))
}

func (rt *PolicyRuntime) checkProtectedWorkspaceTarget(lexAbs, tCanon string, forWrite bool) (bool, string) {
	if rt.spec.Workspace == "" {
		return false, ""
	}
	if tCanon != "" && rt.isPathInWorkspace(tCanon) {
		if prot, reason := checkProtectedSlashPath(filepath.ToSlash(tCanon), forWrite); prot {
			return true, reason
		}
	}
	if lexAbs != "" && rt.isPathInWorkspace(lexAbs) {
		if prot, reason := checkProtectedSlashPath(filepath.ToSlash(lexAbs), forWrite); prot {
			return true, reason
		}
	}
	return false, ""
}

func (rt *PolicyRuntime) checkHardBlockedNet(host string, port int, resolvedIP string) string {
	if host != "" && isCloudMetadataHost(host) {
		return "cloud metadata endpoint is blocked"
	}
	if resolvedIP != "" && isCloudMetadataHost(resolvedIP) {
		return "cloud metadata endpoint is blocked"
	}
	if rt.spec.ControlPort > 0 && port == rt.spec.ControlPort {
		if isLoopbackOrUnspecifiedHostForPortBlock(host) || (resolvedIP != "" && isLoopbackOrUnspecifiedHostForPortBlock(resolvedIP)) {
			return "runner control port is restricted"
		}
	}
	if port > 0 && rt.blockedLoopbackPorts[port] {
		if isLoopbackOrUnspecifiedHostForPortBlock(host) || (resolvedIP != "" && isLoopbackOrUnspecifiedHostForPortBlock(resolvedIP)) {
			return "daemon admin IPC port is restricted"
		}
	}
	if rt.spec.AccessMode != "full" {
		if host != "" && strings.HasSuffix(normalizeHostForSSRF(host), ".localhost") {
			return fmt.Sprintf("subdomain %q under .localhost is blocked", host)
		}
		if host != "" && isNonCanonicalIPHost(host) {
			return fmt.Sprintf("non-canonical IP address encoding %q is blocked", host)
		}
		if addr, ok := parseNormalizedAddr(host); ok && !addr.IsLoopback() && isPrivateOrReservedAddr(addr) {
			return fmt.Sprintf("private or reserved IP address %q is blocked", host)
		}
		if addr, ok := parseNormalizedAddr(resolvedIP); ok && !addr.IsLoopback() && isPrivateOrReservedAddr(addr) {
			return fmt.Sprintf("private or reserved IP address %q is blocked", resolvedIP)
		}
		if resolvedIP != "" && host != "" && !isLoopbackHost(host) && isLoopbackHost(resolvedIP) {
			return fmt.Sprintf("DNS rebinding from %q to loopback address %s is blocked", host, resolvedIP)
		}
	}
	return ""
}

// jailApprover bridges unish.Jail DecisionAsk callbacks (filesystem & network)
// to PolicyRuntime's rule engine and interactive MidExecApprover.
func (rt *PolicyRuntime) jailApprover(ctx context.Context, req unish.AccessRequest) (unish.Decision, error) {
	if req.Speculative {
		return unish.DecisionDeny, nil
	}
	rules := rt.effectiveRules()
	switch req.Op {
	case unish.OpRead, unish.OpList, unish.OpStat, unish.OpChdir:
		rawTarget := nonEmptyStr(req.Path, req.RawPath)
		lexAbs, tCanon, canonDiffers := rt.resolveTargetPaths(rawTarget, req.WorkDir)
		if req.Op != unish.OpStat && rt.isHardBlockedDaemonSecretTarget(lexAbs, tCanon) {
			return unish.DecisionDeny, nil
		}
		if req.Op == unish.OpStat && rt.spec.HarnessAssistant && rt.spec.AllowedCLIExe != "" {
			if (tCanon != "" && sameBinaryPath(tCanon, rt.spec.AllowedCLIExe)) ||
				(lexAbs != "" && sameBinaryPath(lexAbs, rt.spec.AllowedCLIExe)) {
				return unish.DecisionAllow, nil
			}
		}
		if rt.isExtraReadOnlyEscape(lexAbs, tCanon) || rt.isScratchEscape(lexAbs, tCanon) {
			return unish.DecisionDeny, nil
		}
		target := nonEmptyStr(tCanon, rawTarget)
		readAsk := false
		if eff, _ := MatchRules(rules, "fs_read", lexAbs, rt.spec.Workspace); eff == "deny" {
			return unish.DecisionDeny, nil
		} else if eff == "ask" {
			readAsk = true
		}
		if canonDiffers {
			if eff, _ := MatchRules(rules, "fs_read", tCanon, rt.spec.Workspace); eff == "deny" {
				return unish.DecisionDeny, nil
			} else if eff == "ask" {
				readAsk = true
			}
		}
		if req.Op != unish.OpStat && rt.isSensitiveDaemonTarget(lexAbs, tCanon) {
			switch NormalizeGuardPolicy(rt.spec.SensitiveDaemonReadPolicy) {
			case "deny":
				return unish.DecisionDeny, nil
			case "allow":
				// Extra sensitive-daemon read guard disabled by host setting;
				// fall through to normal rules and workspace sandbox checks.
			default:
				if rt.hasSensitiveReadCallGrant(lexAbs, tCanon) {
					return unish.DecisionAllow, nil
				}
				allowed, err := rt.promptUser(ctx, MidExecApprovalReq{
					Capability:      "fs_read",
					Target:          target,
					Reason:          fmt.Sprintf("Reading protected daemon path %q requires explicit one-time confirmation", target),
					Risk:            "high",
					AccessMode:      rt.promptAccessMode(),
					GuardKind:       GuardKindSensitiveDaemonRead,
					ProposedRule:    nil,
					CanAllowSession: false,
					CanAllowAlways:  false,
				})
				if err != nil || !allowed {
					return unish.DecisionDeny, err
				}
				return unish.DecisionAllow, nil
			}
		}
		prot, protReason := rt.checkProtectedWorkspaceTarget(lexAbs, tCanon, false)
		if !readAsk && (allowsPathByRule(rules, "fs_read", target, rt.spec.Workspace, prot) || allowsPathByRule(rules, "fs_write", target, rt.spec.Workspace, prot)) {
			return unish.DecisionAllow, nil
		}
		if !readAsk && rt.isSafeWorkspaceEnvTemplate(lexAbs, tCanon) {
			return unish.DecisionAllow, nil
		}
		prop, ok := ProposePathRule("fs_read", target, rt.spec.Workspace, prot)
		reason := "Reading file requires approval"
		risk := "medium"
		if prot && protReason != "" {
			reason = protReason
			risk = "high"
		} else if rt.spec.Workspace != "" {
			reason = "Read file outside workspace"
		}
		allowed, err := rt.promptUser(ctx, MidExecApprovalReq{
			Capability:      "fs_read",
			Target:          target,
			Reason:          reason,
			Risk:            risk,
			AccessMode:      rt.promptAccessMode(),
			ProposedRule:    prop,
			CanAllowSession: ok,
			CanAllowAlways:  ok,
		})
		if err != nil || !allowed {
			return unish.DecisionDeny, err
		}
		return unish.DecisionAllow, nil

	case unish.OpWrite, unish.OpDelete, unish.OpLink:
		rawTarget := nonEmptyStr(req.Path, req.RawPath)
		lexAbs, tCanon, canonDiffers := rt.resolveTargetPaths(rawTarget, req.WorkDir)
		target := nonEmptyStr(tCanon, rawTarget)
		if rt.isHardBlockedDaemonSecretTarget(lexAbs, tCanon) {
			return unish.DecisionDeny, nil
		}
		if rt.isUnderExtraReadOnlyRoot(lexAbs) || rt.isUnderExtraReadOnlyRoot(tCanon) {
			return unish.DecisionDeny, nil
		}
		if rt.isScratchEscape(lexAbs, tCanon) {
			return unish.DecisionDeny, nil
		}
		if rt.isSensitiveDaemonTarget(lexAbs, tCanon) {
			return unish.DecisionDeny, nil
		}
		if rt.isUnderReadOnlyProject(lexAbs) || rt.isUnderReadOnlyProject(tCanon) {
			return unish.DecisionDeny, nil
		}
		if eff, _ := MatchRules(rules, "fs_write", lexAbs, rt.spec.Workspace); eff == "deny" {
			return unish.DecisionDeny, nil
		}
		if canonDiffers {
			if eff, _ := MatchRules(rules, "fs_write", tCanon, rt.spec.Workspace); eff == "deny" {
				return unish.DecisionDeny, nil
			}
		}
		prot, protReason := rt.checkProtectedWorkspaceTarget(lexAbs, tCanon, true)
		if allowsPathByRule(rules, "fs_write", target, rt.spec.Workspace, prot) {
			return unish.DecisionAllow, nil
		}
		prop, ok := ProposePathRule("fs_write", target, rt.spec.Workspace, prot)
		risk := "medium"
		reason := "Write file outside workspace"
		if prot && protReason != "" {
			reason = protReason
			risk = "high"
		}
		allowed, err := rt.promptUser(ctx, MidExecApprovalReq{
			Capability:      "fs_write",
			Target:          target,
			Reason:          reason,
			Risk:            risk,
			AccessMode:      rt.promptAccessMode(),
			ProposedRule:    prop,
			CanAllowSession: ok,
			CanAllowAlways:  ok,
		})
		if err != nil || !allowed {
			return unish.DecisionDeny, err
		}
		return unish.DecisionAllow, nil

	case unish.OpNetConnect, unish.OpNetListen:
		if blockReason := rt.checkHardBlockedNet(req.Host, req.Port, req.ResolvedIP); blockReason != "" {
			return unish.DecisionDeny, nil
		}
		hostTarget := formatNetTarget(req.Host, req.Port)
		if eff, _ := MatchRules(rules, "net", hostTarget, rt.spec.Workspace); eff == "deny" {
			return unish.DecisionDeny, nil
		} else if eff == "allow" {
			return unish.DecisionAllow, nil
		}
		if req.Op == unish.OpNetConnect && rt.isAllowedLoopbackPort(req.Host, req.Port, req.ResolvedIP) {
			return unish.DecisionAllow, nil
		}
		prop, ok := ProposeNetRule(req.Host)
		reason := "Outbound network request requires approval"
		if req.Op == unish.OpNetListen {
			reason = "Binding network listener requires approval"
			prop, ok = nil, false
		}
		allowed, err := rt.promptUser(ctx, MidExecApprovalReq{
			Capability:      "net",
			Target:          hostTarget,
			Reason:          reason,
			Risk:            "medium",
			AccessMode:      rt.promptAccessMode(),
			ProposedRule:    prop,
			CanAllowSession: ok,
			CanAllowAlways:  ok,
		})
		if err != nil || !allowed {
			return unish.DecisionDeny, err
		}
		return unish.DecisionAllow, nil

	default:
		return unish.DecisionDeny, nil
	}
}

func (rt *PolicyRuntime) promptAccessMode() string {
	switch rt.spec.AccessMode {
	case "ask", "full":
		return rt.spec.AccessMode
	default:
		return "auto"
	}
}

// CheckAccess implements unish.CapabilityHook.
func (h *PolicyCapabilityHook) CheckAccess(ctx context.Context, req unish.AccessRequest) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	rt := h.rt
	rules := rt.effectiveRules()

	switch req.Op {
	case unish.OpExec:
		return rt.checkExecAccess(ctx, req, false)

	case unish.OpRead, unish.OpList, unish.OpStat, unish.OpChdir:
		rawTarget := nonEmptyStr(req.Path, req.RawPath)
		lexAbs, tCanon, canonDiffers := rt.resolveTargetPaths(rawTarget, req.WorkDir)
		if req.Op != unish.OpStat && rt.isHardBlockedDaemonSecretTarget(lexAbs, tCanon) {
			return &unish.AccessDenialError{
				Op:     req.Op,
				Target: rawTarget,
				Reason: "accessing protected daemon secret path is not allowed",
			}
		}
		if req.Op == unish.OpStat && rt.spec.HarnessAssistant && rt.spec.AllowedCLIExe != "" {
			if (tCanon != "" && sameBinaryPath(tCanon, rt.spec.AllowedCLIExe)) ||
				(lexAbs != "" && sameBinaryPath(lexAbs, rt.spec.AllowedCLIExe)) {
				return nil
			}
		}
		if rt.isExtraReadOnlyEscape(lexAbs, tCanon) {
			return &unish.AccessDenialError{
				Op:     req.Op,
				Target: rawTarget,
				Reason: "symlink escapes read-only root",
			}
		}
		if rt.isScratchEscape(lexAbs, tCanon) {
			return &unish.AccessDenialError{
				Op:     req.Op,
				Target: rawTarget,
				Reason: "symlink escapes scratch root",
			}
		}
		readAsk := false
		if eff, r := MatchRules(rules, "fs_read", lexAbs, rt.spec.Workspace); eff == "deny" {
			return &unish.AccessDenialError{
				Op:     req.Op,
				Target: rawTarget,
				Reason: fmt.Sprintf("path blocked by permission rule %q", r.Pattern),
			}
		} else if eff == "ask" {
			readAsk = true
		}
		if canonDiffers {
			if eff, r := MatchRules(rules, "fs_read", tCanon, rt.spec.Workspace); eff == "deny" {
				return &unish.AccessDenialError{
					Op:     req.Op,
					Target: rawTarget,
					Reason: fmt.Sprintf("path blocked by permission rule %q", r.Pattern),
				}
			} else if eff == "ask" {
				readAsk = true
			}
		}
		if req.Op != unish.OpStat && rt.isSensitiveDaemonTarget(lexAbs, tCanon) {
			switch NormalizeGuardPolicy(rt.spec.SensitiveDaemonReadPolicy) {
			case "deny":
				return &unish.AccessDenialError{
					Op:     req.Op,
					Target: rawTarget,
					Reason: "reading protected daemon path is denied by host security settings",
				}
			case "allow":
				// Extra sensitive-daemon read guard disabled by host setting;
				// fall through to normal rules and workspace sandbox checks.
			default:
				if rt.hasSensitiveReadCallGrant(lexAbs, tCanon) {
					return nil
				}
				if req.Speculative {
					return &unish.AccessDenialError{
						Op:     req.Op,
						Target: rawTarget,
						Reason: "speculative access to protected daemon path denied",
					}
				}
				target := nonEmptyStr(tCanon, lexAbs)
				allowed, err := rt.promptUser(ctx, MidExecApprovalReq{
					Capability:      "fs_read",
					Target:          target,
					Reason:          fmt.Sprintf("Reading protected daemon path %q requires explicit one-time confirmation", target),
					Risk:            "high",
					AccessMode:      rt.promptAccessMode(),
					GuardKind:       GuardKindSensitiveDaemonRead,
					ProposedRule:    nil,
					CanAllowSession: false,
					CanAllowAlways:  false,
				})
				if err != nil {
					return err
				}
				if !allowed {
					return &unish.AccessDenialError{
						Op:     req.Op,
						Target: rawTarget,
						Reason: "reading protected daemon path denied",
					}
				}
				return nil
			}
		}
		if readAsk && req.Op != unish.OpStat {
			dec, err := rt.jailApprover(ctx, req)
			if err != nil {
				return err
			}
			if dec != unish.DecisionAllow {
				return &unish.AccessDenialError{
					Op:     req.Op,
					Target: rawTarget,
					Reason: fmt.Sprintf("read %q denied by user", rawTarget),
				}
			}
		}
		prot, protReason := rt.checkProtectedWorkspaceTarget(lexAbs, tCanon, false)
		if !readAsk && tCanon != "" && (allowsPathByRule(rules, "fs_read", tCanon, rt.spec.Workspace, prot) || allowsPathByRule(rules, "fs_write", tCanon, rt.spec.Workspace, prot)) {
			return nil
		}
		if rt.spec.AccessMode != "full" {
			if rt.isSafeWorkspaceEnvTemplate(lexAbs, tCanon) {
				return nil
			}
			// Allow `ls -la` in workspace root to stat the `..` entry (exact parent
			// directory metadata only — never OpList, OpRead, OpChdir, or sibling files).
			if req.Op == unish.OpStat && rt.isWorkspaceParentDir(tCanon) {
				return nil
			}
			if prot && req.Op != unish.OpStat {
				dec, err := rt.jailApprover(ctx, unish.AccessRequest{
					Op:          req.Op,
					Command:     req.Command,
					Path:        nonEmptyStr(tCanon, lexAbs),
					RawPath:     rawTarget,
					WorkDir:     req.WorkDir,
					Speculative: req.Speculative,
				})
				if err != nil {
					return err
				}
				if dec != unish.DecisionAllow {
					return &unish.AccessDenialError{
						Op:     req.Op,
						Target: rawTarget,
						Reason: nonEmptyStr(protReason, "access to protected workspace path denied"),
					}
				}
				if tCanon != "" && rt.isPathInWorkspace(tCanon) {
					return nil
				}
			}
		}
		if err := rt.jail.CheckAccess(ctx, req); err != nil {
			return err
		}
		if tCanon != "" && (!sameCleanOSPath(rawTarget, tCanon) || (req.Path != "" && !sameCleanOSPath(req.Path, tCanon))) {
			canonReq := req
			canonReq.Path = tCanon
			canonReq.RawPath = tCanon
			if err := rt.jail.CheckAccess(ctx, canonReq); err != nil {
				return err
			}
		}
		return nil

	case unish.OpWrite, unish.OpDelete, unish.OpLink:
		rawTarget := nonEmptyStr(req.Path, req.RawPath)
		lexAbs, tCanon, canonDiffers := rt.resolveTargetPaths(rawTarget, req.WorkDir)
		linkLex, linkCanon, linkDiffers := "", "", false
		if req.TargetPath != "" {
			linkLex, linkCanon, linkDiffers = rt.resolveTargetPaths(req.TargetPath, req.WorkDir)
		}
		if rt.isHardBlockedDaemonSecretTarget(lexAbs, tCanon) ||
			(req.TargetPath != "" && rt.isHardBlockedDaemonSecretTarget(linkLex, linkCanon)) {
			return &unish.AccessDenialError{
				Op:     req.Op,
				Target: rawTarget,
				Reason: "modifying protected daemon secret path is not allowed",
			}
		}
		if rt.isUnderExtraReadOnlyRoot(lexAbs) || rt.isUnderExtraReadOnlyRoot(tCanon) ||
			(req.TargetPath != "" && (rt.isUnderExtraReadOnlyRoot(linkLex) || rt.isUnderExtraReadOnlyRoot(linkCanon))) {
			return &unish.AccessDenialError{
				Op:     req.Op,
				Target: rawTarget,
				Reason: "write not allowed in read-only root",
			}
		}
		if rt.isScratchEscape(lexAbs, tCanon) ||
			(req.TargetPath != "" && rt.isScratchEscape(linkLex, linkCanon)) {
			return &unish.AccessDenialError{
				Op:     req.Op,
				Target: rawTarget,
				Reason: "symlink escapes scratch root",
			}
		}
		if rt.isSensitiveDaemonTarget(lexAbs, tCanon) ||
			(req.TargetPath != "" && rt.isSensitiveDaemonTarget(linkLex, linkCanon)) {
			return &unish.AccessDenialError{
				Op:     req.Op,
				Target: rawTarget,
				Reason: "modifying protected daemon path is not allowed",
			}
		}
		if rt.isUnderReadOnlyProject(lexAbs) || rt.isUnderReadOnlyProject(tCanon) ||
			(req.TargetPath != "" && (rt.isUnderReadOnlyProject(linkLex) || rt.isUnderReadOnlyProject(linkCanon))) {
			return &unish.AccessDenialError{
				Op:     req.Op,
				Target: rawTarget,
				Reason: "write not allowed in read-only mode",
			}
		}
		if eff, r := MatchRules(rules, "fs_write", lexAbs, rt.spec.Workspace); eff == "deny" {
			return &unish.AccessDenialError{
				Op:     req.Op,
				Target: rawTarget,
				Reason: fmt.Sprintf("path blocked by permission rule %q", r.Pattern),
			}
		} else if eff == "ask" {
			dec, err := rt.jailApprover(ctx, req)
			if err != nil {
				return err
			}
			if dec != unish.DecisionAllow {
				return &unish.AccessDenialError{
					Op:     req.Op,
					Target: rawTarget,
					Reason: fmt.Sprintf("write %q denied by user", rawTarget),
				}
			}
		}
		if canonDiffers {
			if eff, r := MatchRules(rules, "fs_write", tCanon, rt.spec.Workspace); eff == "deny" {
				return &unish.AccessDenialError{
					Op:     req.Op,
					Target: rawTarget,
					Reason: fmt.Sprintf("path blocked by permission rule %q", r.Pattern),
				}
			} else if eff == "ask" {
				dec, err := rt.jailApprover(ctx, req)
				if err != nil {
					return err
				}
				if dec != unish.DecisionAllow {
					return &unish.AccessDenialError{
						Op:     req.Op,
						Target: rawTarget,
						Reason: fmt.Sprintf("write %q denied by user", rawTarget),
					}
				}
			}
		}
		if req.TargetPath != "" {
			if eff, r := MatchRules(rules, "fs_write", linkLex, rt.spec.Workspace); eff == "deny" {
				return &unish.AccessDenialError{
					Op:     req.Op,
					Target: req.TargetPath,
					Reason: fmt.Sprintf("path blocked by permission rule %q", r.Pattern),
				}
			}
			if linkDiffers {
				if eff, r := MatchRules(rules, "fs_write", linkCanon, rt.spec.Workspace); eff == "deny" {
					return &unish.AccessDenialError{
						Op:     req.Op,
						Target: req.TargetPath,
						Reason: fmt.Sprintf("path blocked by permission rule %q", r.Pattern),
					}
				}
			}
		}
		prot, protReason := rt.checkProtectedWorkspaceTarget(lexAbs, tCanon, true)
		if !prot && req.TargetPath != "" {
			prot, protReason = rt.checkProtectedWorkspaceTarget(linkLex, linkCanon, true)
		}
		if req.Op != unish.OpLink && tCanon != "" && allowsPathByRule(rules, "fs_write", tCanon, rt.spec.Workspace, prot) {
			return nil
		}
		if rt.spec.AccessMode != "full" && prot {
			dec, err := rt.jailApprover(ctx, unish.AccessRequest{
				Op:          req.Op,
				Command:     req.Command,
				Path:        nonEmptyStr(tCanon, lexAbs),
				RawPath:     rawTarget,
				TargetPath:  req.TargetPath,
				WorkDir:     req.WorkDir,
				Speculative: req.Speculative,
			})
			if err != nil {
				return err
			}
			if dec != unish.DecisionAllow {
				return &unish.AccessDenialError{
					Op:     req.Op,
					Target: rawTarget,
					Reason: nonEmptyStr(protReason, "modifying protected workspace path denied"),
				}
			}
			if req.Op != unish.OpLink && tCanon != "" && rt.isPathInWorkspace(tCanon) {
				return nil
			}
		}
		if err := rt.jail.CheckAccess(ctx, req); err != nil {
			return err
		}
		needCanonCheck := (tCanon != "" && (!sameCleanOSPath(rawTarget, tCanon) || (req.Path != "" && !sameCleanOSPath(req.Path, tCanon)))) ||
			(req.TargetPath != "" && linkCanon != "" && !sameCleanOSPath(req.TargetPath, linkCanon))
		if needCanonCheck {
			canonReq := req
			if tCanon != "" {
				canonReq.Path = tCanon
				canonReq.RawPath = tCanon
			}
			if req.TargetPath != "" && linkCanon != "" {
				canonReq.TargetPath = linkCanon
			}
			if err := rt.jail.CheckAccess(ctx, canonReq); err != nil {
				return err
			}
		}
		return nil

	case unish.OpNetConnect, unish.OpNetListen:
		hostTarget := formatNetTarget(req.Host, req.Port)
		if blockReason := rt.checkHardBlockedNet(req.Host, req.Port, req.ResolvedIP); blockReason != "" {
			return &unish.AccessDenialError{
				Op:     req.Op,
				Target: nonEmptyStr(hostTarget, req.ResolvedIP),
				Reason: blockReason,
			}
		}
		netAsk := false
		netAskPat := ""
		netAskTarget := nonEmptyStr(hostTarget, req.ResolvedIP)
		if eff, r := MatchRules(rules, "net", hostTarget, rt.spec.Workspace); eff == "deny" {
			return &unish.AccessDenialError{
				Op:     req.Op,
				Target: hostTarget,
				Reason: fmt.Sprintf("network host blocked by permission rule %q", r.Pattern),
			}
		} else if eff == "ask" {
			netAsk = true
			netAskPat = r.Pattern
			netAskTarget = hostTarget
		}
		if req.ResolvedIP != "" {
			resolvedTarget := formatNetTarget(req.ResolvedIP, req.Port)
			if eff, r := MatchRules(rules, "net", resolvedTarget, rt.spec.Workspace); eff == "deny" {
				return &unish.AccessDenialError{
					Op:     req.Op,
					Target: resolvedTarget,
					Reason: fmt.Sprintf("network address blocked by permission rule %q", r.Pattern),
				}
			} else if eff == "ask" && !netAsk {
				netAsk = true
				netAskPat = r.Pattern
				netAskTarget = resolvedTarget
			}
		}
		if netAsk {
			allowed, err := rt.promptUser(ctx, MidExecApprovalReq{
				Capability:      "net",
				Target:          netAskTarget,
				Reason:          fmt.Sprintf("Network access to %q requires approval by rule %q", netAskTarget, netAskPat),
				Risk:            "medium",
				AccessMode:      rt.promptAccessMode(),
				CanAllowSession: false,
				CanAllowAlways:  false,
			})
			if err != nil {
				return err
			}
			if !allowed {
				return &unish.AccessDenialError{
					Op:     req.Op,
					Target: netAskTarget,
					Reason: "permission denied by user",
				}
			}
			return nil
		}
		if req.Op == unish.OpNetConnect && rt.isAllowedLoopbackPort(req.Host, req.Port, req.ResolvedIP) {
			return nil
		}
		return rt.jail.CheckAccess(ctx, req)

	default:
		return rt.jail.CheckAccess(ctx, req)
	}
}

// DialContext implements unish.CapabilityHook.
func (h *PolicyCapabilityHook) DialContext(ctx context.Context, cmdName, network, address string) (net.Conn, error) {
	host, port := parseNetHostPort(address)
	if blockReason := h.rt.checkHardBlockedNet(host, port, ""); blockReason != "" {
		return nil, &unish.AccessDenialError{
			Op:     unish.OpNetConnect,
			Target: address,
			Reason: blockReason,
		}
	}
	if eff, r := MatchRules(h.rt.effectiveRules(), "net", address, h.rt.spec.Workspace); eff == "deny" {
		return nil, &unish.AccessDenialError{
			Op:     unish.OpNetConnect,
			Target: address,
			Reason: fmt.Sprintf("network host blocked by permission rule %q", r.Pattern),
		}
	}
	return h.rt.jail.DialContext(ctx, cmdName, network, address)
}

// Listen implements unish.CapabilityHook.
func (h *PolicyCapabilityHook) Listen(ctx context.Context, cmdName, network, address string) (net.Listener, error) {
	host, port := parseNetHostPort(address)
	if blockReason := h.rt.checkHardBlockedNet(host, port, ""); blockReason != "" {
		return nil, &unish.AccessDenialError{
			Op:     unish.OpNetListen,
			Target: address,
			Reason: blockReason,
		}
	}
	if eff, r := MatchRules(h.rt.effectiveRules(), "net", address, h.rt.spec.Workspace); eff == "deny" {
		return nil, &unish.AccessDenialError{
			Op:     unish.OpNetListen,
			Target: address,
			Reason: fmt.Sprintf("network address blocked by permission rule %q", r.Pattern),
		}
	}
	return h.rt.jail.Listen(ctx, cmdName, network, address)
}

// ListenPacket implements unish.CapabilityHook.
func (h *PolicyCapabilityHook) ListenPacket(ctx context.Context, cmdName, network, address string) (net.PacketConn, error) {
	host, port := parseNetHostPort(address)
	if blockReason := h.rt.checkHardBlockedNet(host, port, ""); blockReason != "" {
		return nil, &unish.AccessDenialError{
			Op:     unish.OpNetListen,
			Target: address,
			Reason: blockReason,
		}
	}
	if eff, r := MatchRules(h.rt.effectiveRules(), "net", address, h.rt.spec.Workspace); eff == "deny" {
		return nil, &unish.AccessDenialError{
			Op:     unish.OpNetListen,
			Target: address,
			Reason: fmt.Sprintf("network address blocked by permission rule %q", r.Pattern),
		}
	}
	return h.rt.jail.ListenPacket(ctx, cmdName, network, address)
}

func formatScratchEnvPath(p string) string {
	p = strings.Trim(strings.TrimSpace(p), `"`)
	if p == "" {
		return ""
	}
	if runtime.GOOS == "windows" && strings.HasPrefix(p, `\\?\`) && !strings.HasPrefix(strings.ToUpper(p), `\\?\UNC\`) {
		p = p[4:]
	}
	p = normalizePlatformPath(p)
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return filepath.ToSlash(filepath.Clean(p))
}

func (rt *PolicyRuntime) brainDirEnvValue() string {
	if rt == nil || strings.TrimSpace(rt.spec.BrainDir) == "" {
		return ""
	}
	return formatScratchEnvPath(rt.spec.BrainDir)
}

func (rt *PolicyRuntime) swarmScratchEnvValue() string {
	if rt == nil {
		return ""
	}
	for _, sr := range rt.spec.ExtraScratchRoots {
		if strings.TrimSpace(sr) != "" {
			return formatScratchEnvPath(sr)
		}
	}
	return ""
}

func matchesEnvKeyName(k, upper, canonical string) bool {
	if k == canonical {
		return true
	}
	return runtime.GOOS == "windows" && upper == canonical
}

// isQJSBootstrapEnvKey reports whether upper is one of the internal QuickJS
// worker_threads / child_process.fork IPC bootstrap variables consumed by
// qjs.RunScript before hiding all __INDIRECT_* keys from JS process.env.
func isQJSBootstrapEnvKey(upper string) bool {
	switch upper {
	case "__INDIRECT_WORKER_THREAD_ID", "__INDIRECT_WORKER_THREAD", "__INDIRECT_WORKER_ID",
		"__INDIRECT_WORKER_DATA", "__INDIRECT_WORKER_DATA_FILE", "__INDIRECT_WORKER_EVAL_FILE",
		"__INDIRECT_WORKER_ENV_DATA", "__INDIRECT_WT_CTL_PORT", "__INDIRECT_WT_TOKEN",
		"__INDIRECT_FORK_IPC":
		return true
	}
	return false
}

// PrepareEnv injects session TMPDIR/TEMP/TMP, BRAIN_DIR, and SWARM_SCRATCH,
// strips internal __INDIRECT_* variables, strips non-existent PATH entries that
// would otherwise trigger outside-jail stat prompts during binary lookup, and
// scrubs daemon secrets, proxy credentials, and dangerous loader/execution
// environment overrides when jailed.
func (rt *PolicyRuntime) PrepareEnv(env []string) []string {
	out := make([]string, 0, len(env)+6)
	jailed := rt.spec.AccessMode != "full"
	brainEnv := rt.brainDirEnvValue()
	scratchEnv := rt.swarmScratchEnvValue()
	seenTmp := map[string]bool{}
	seenBrain := false
	seenScratch := false
	seenPath := false
	for _, kv := range env {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		k := kv[:idx]
		v := kv[idx+1:]
		upper := strings.ToUpper(strings.TrimSpace(k))
		if strings.HasPrefix(upper, "__INDIRECT_") {
			continue
		}
		if jailed {
			if isDangerousLoaderEnv(upper) || (isDaemonSecretEnvKey(k) && !(rt.spec.HarnessAssistant && isHarnessAdminEnvKey(k))) {
				continue
			}
			v = sanitizeProxyEnvVal(k, v)
		}
		if rt.spec.TmpDir != "" && (upper == "TMPDIR" || upper == "TEMP" || upper == "TMP") {
			if seenTmp[upper] {
				continue
			}
			seenTmp[upper] = true
			out = append(out, k+"="+rt.spec.TmpDir)
			continue
		}
		if brainEnv != "" && matchesEnvKeyName(k, upper, "BRAIN_DIR") {
			if seenBrain {
				continue
			}
			seenBrain = true
			out = append(out, "BRAIN_DIR="+brainEnv)
			continue
		}
		if scratchEnv != "" && matchesEnvKeyName(k, upper, "SWARM_SCRATCH") {
			if seenScratch {
				continue
			}
			seenScratch = true
			out = append(out, "SWARM_SCRATCH="+scratchEnv)
			continue
		}
		if jailed && upper == "PATH" {
			if runtime.GOOS == "windows" {
				if seenPath {
					continue
				}
				seenPath = true
				k = "PATH"
			}
			out = append(out, k+"="+rt.sanitizePathEnvValue(v, rt.spec.Workspace))
			continue
		}
		out = append(out, k+"="+v)
	}
	if rt.spec.TmpDir != "" {
		for _, k := range []string{"TMPDIR", "TEMP", "TMP"} {
			if !seenTmp[k] {
				out = append(out, k+"="+rt.spec.TmpDir)
			}
		}
	}
	if brainEnv != "" && !seenBrain {
		out = append(out, "BRAIN_DIR="+brainEnv)
	}
	if scratchEnv != "" && !seenScratch {
		out = append(out, "SWARM_SCRATCH="+scratchEnv)
	}
	return out
}

// scrubJailedDaemonEnv strips daemon secrets, internal __INDIRECT_* variables,
// dangerous loader/execution overrides, and embedded proxy URL credentials.
func scrubJailedDaemonEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		k := kv[:idx]
		v := kv[idx+1:]
		upper := strings.ToUpper(strings.TrimSpace(k))
		if strings.HasPrefix(upper, "__INDIRECT_") {
			continue
		}
		if isDangerousLoaderEnv(upper) || isDaemonSecretEnvKey(k) {
			continue
		}
		v = sanitizeProxyEnvVal(k, v)
		out = append(out, k+"="+v)
	}
	return out
}

func (rt *PolicyRuntime) isCoveredByReadableRoot(p string) bool {
	if p == "" || len(rt.readableRoots) == 0 {
		return true
	}
	for _, r := range rt.readableRoots {
		if isUnderCleanOSPath(r, p) {
			return true
		}
	}
	return false
}

func (rt *PolicyRuntime) sanitizePathEnvValue(rawPath, workDir string) string {
	if strings.TrimSpace(rawPath) == "" {
		return ""
	}
	parts := filepath.SplitList(rawPath)
	kept := make([]string, 0, len(parts))
	for _, entry := range parts {
		d := strings.Trim(strings.TrimSpace(entry), `"`)
		if runtime.GOOS == "windows" && strings.HasPrefix(d, `\\?\`) && !strings.HasPrefix(strings.ToUpper(d), `\\?\UNC\`) {
			d = d[4:]
		}
		if d == "" {
			continue
		}
		checkDir := d
		if !filepath.IsAbs(checkDir) && workDir != "" {
			checkDir = filepath.Join(workDir, checkDir)
		}
		checkDir = filepath.Clean(checkDir)
		info, err := os.Stat(checkDir)
		if err != nil || !info.IsDir() {
			continue
		}
		if len(rt.readableRoots) > 0 {
			if !rt.isCoveredByReadableRoot(checkDir) {
				continue
			}
			if c, cerr := canonicalOrParent(checkDir); cerr == nil && c != "" && !rt.isCoveredByReadableRoot(c) {
				continue
			}
		}
		kept = append(kept, checkDir)
	}
	return strings.Join(kept, string(filepath.ListSeparator))
}

func (rt *PolicyRuntime) checkExecAccess(ctx context.Context, req unish.AccessRequest, allowSelfJS bool) error {
	rules := rt.effectiveRules()
	binPath := nonEmptyStr(req.Binary, req.Path)
	argv := append([]string(nil), req.Argv...)
	if len(argv) == 0 && binPath != "" {
		argv = []string{binPath}
	}
	if rt.spec.ControlPort > 0 && argvTargetsControlPort(argv, rt.spec.ControlPort) {
		return &unish.AccessDenialError{
			Op:     unish.OpExec,
			Target: nonEmptyStr(strings.Join(argv, " "), binPath),
			Reason: "runner control port is restricted",
		}
	}
	for _, bp := range rt.spec.BlockedLoopbackPorts {
		if bp > 0 && argvTargetsControlPort(argv, bp) {
			return &unish.AccessDenialError{
				Op:     unish.OpExec,
				Target: nonEmptyStr(strings.Join(argv, " "), binPath),
				Reason: "daemon admin IPC port is restricted",
			}
		}
	}
	// Prevent writable-root binary spoofing (`PATH="$PWD:$PATH" git` or `./git`):
	// if the resolved binary lives inside a writable root (workspace, tmpDir, brainDir),
	// evaluate it as a local path binary rather than crediting a bare system basename!
	if len(argv) > 0 && !strings.ContainsAny(argv[0], `/\`) && binPath != "" && rt.isInsideWritableRoot(binPath) {
		argv[0] = binPath
	}
	workDir := nonEmptyStr(req.WorkDir, rt.spec.Workspace)
	if binPath != "" {
		binLex, binCanon, _ := rt.resolveTargetPaths(binPath, workDir)
		if rt.isHardBlockedDaemonSecretTarget(binLex, binCanon) {
			return &unish.AccessDenialError{
				Op:     unish.OpExec,
				Target: binPath,
				Reason: "executing protected daemon secret path is not allowed",
			}
		}
	}
	if rt.spec.HarnessAssistant && len(argv) > 1 {
		for _, arg := range argv[1:] {
			cand := strings.TrimSpace(arg)
			if cand == "" {
				continue
			}
			if eq := strings.IndexByte(cand, '='); eq > 0 {
				prefix := strings.ToLower(cand[:eq])
				if strings.HasPrefix(cand, "-") || prefix == "if" || prefix == "of" {
					cand = strings.TrimSpace(cand[eq+1:])
				}
			}
			cand = strings.TrimLeft(cand, "@<")
			cand = strings.TrimSpace(cand)
			if cand == "" {
				continue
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
			aLex, aCanon, _ := rt.resolveTargetPaths(cand, workDir)
			if rt.isHardBlockedDaemonSecretTarget(aLex, aCanon) {
				return &unish.AccessDenialError{
					Op:     unish.OpExec,
					Target: nonEmptyStr(strings.Join(argv, " "), binPath),
					Reason: "accessing protected daemon secret path is not allowed",
				}
			}
		}
	}
	evalMode := rt.spec.AccessMode
	if evalMode == "" {
		evalMode = "auto"
	}

	selfExe, _ := os.Executable()
	matchesAllowedCLI := rt.spec.HarnessAssistant && rt.spec.AllowedCLIExe != "" && binPath != "" &&
		(sameBinaryPath(binPath, rt.spec.AllowedCLIExe) || (len(argv) > 0 && sameBinaryPath(argv[0], rt.spec.AllowedCLIExe)))
	matchesSelfExe := selfExe != "" && binPath != "" &&
		(sameBinaryPath(binPath, selfExe) || (len(argv) > 0 && sameBinaryPath(argv[0], selfExe)))

	// Hard-deny invoking the current daemon/runner executable with internal daemon
	// role flags (such as --runner-command, --runner, --worker, --sh-c) from shell
	// in ALL sessions and ALL access modes. Direct qjs --js / --js-exec-direct
	// spawns are checked separately under allowSelfJS below.
	if matchesSelfExe && !matchesAllowedCLI {
		if !allowSelfJS {
			if badFlag, found := hasInternalDaemonRoleFlagBeforeDashDash(argv[1:]); found {
				return &unish.AccessDenialError{
					Op:     unish.OpExec,
					Target: nonEmptyStr(strings.Join(argv, " "), binPath),
					Reason: fmt.Sprintf("internal daemon role flag %q is forbidden", badFlag),
				}
			}
		} else {
			for _, a := range argv[1:] {
				if a == "--" {
					break
				}
				if a == "--js" || a == "--js-exec-direct" {
					continue
				}
				if isInternalDaemonRoleFlag(a) {
					return &unish.AccessDenialError{
						Op:     unish.OpExec,
						Target: nonEmptyStr(strings.Join(argv, " "), binPath),
						Reason: fmt.Sprintf("internal daemon role flag %q is forbidden", a),
					}
				}
			}
		}
	}

	// In HarnessAssistant mode, match strictly against rt.spec.AllowedCLIExe
	// (NEVER against the ephemeral --runner copy's os.Executable()), hard-deny
	// any internal daemon role flag anywhere before `--` and any non-allowlisted
	// or bare invocation, and enforce read-only vs mutating approval semantics.
	if matchesAllowedCLI && len(argv) >= 1 {
		rawCmdStr := normalizeExecString(strings.Join(argv, " "))
		subcmd, action, readOnly, denyReason := classifyHarnessCLIArgs(argv[1:], nil)
		if denyReason != "" {
			return &unish.AccessDenialError{
				Op:     unish.OpExec,
				Target: nonEmptyStr(rawCmdStr, binPath),
				Reason: denyReason,
			}
		}
		slashExe := filepath.ToSlash(filepath.Clean(rt.spec.AllowedCLIExe))
		slashCmdStr := normalizeExecString(strings.Join(append([]string{slashExe}, argv[1:]...), " "))
		exactExeCmdStr := normalizeExecString(strings.Join(append([]string{rt.spec.AllowedCLIExe}, argv[1:]...), " "))
		baseCmdStr := normalizeExecString(strings.Join(append([]string{baseProgName(binPath)}, argv[1:]...), " "))
		cmdCandidates := []string{rawCmdStr}
		for _, c := range []string{exactExeCmdStr, slashCmdStr, baseCmdStr} {
			if c != "" && c != rawCmdStr {
				cmdCandidates = append(cmdCandidates, c)
			}
		}
		explicitAsk := false
		explicitAllow := false
		for _, cand := range cmdCandidates {
			eff, r := MatchRules(rules, "exec", cand, rt.spec.Workspace)
			switch eff {
			case "deny":
				return &unish.AccessDenialError{
					Op:     unish.OpExec,
					Target: rawCmdStr,
					Reason: fmt.Sprintf("Command %q blocked by permission rule %q", rawCmdStr, r.Pattern),
				}
			case "ask":
				explicitAsk = true
			case "allow":
				explicitAllow = true
			}
		}
		if eff, r := MatchRules(rules, "tool", "bash", rt.spec.Workspace); eff == "deny" {
			return &unish.AccessDenialError{
				Op:     unish.OpExec,
				Target: rawCmdStr,
				Reason: fmt.Sprintf("Blocked by permission rule %q", r.Pattern),
			}
		}
		if rt.spec.ProjectReadOnly && !readOnly {
			return &unish.AccessDenialError{
				Op:     unish.OpExec,
				Target: rawCmdStr,
				Reason: fmt.Sprintf("Read-only mode does not permit mutating Harness CLI command %q", strings.TrimSpace(subcmd+" "+action)),
			}
		}
		if !explicitAsk && evalMode == "full" {
			return nil
		}
		if !explicitAsk && readOnly && evalMode == "auto" {
			return nil
		}
		if !explicitAsk && explicitAllow {
			return nil
		}
		if !explicitAsk && evalMode == "ask" && readOnly {
			if eff, _ := MatchRules(rules, "tool", "bash", rt.spec.Workspace); eff == "allow" {
				return nil
			}
		}
		label := strings.TrimSpace(subcmd + " " + action)
		reason := fmt.Sprintf("Harness CLI command %q requires confirmation", label)
		risk := "medium"
		if !readOnly {
			reason = fmt.Sprintf("Harness CLI mutation %q requires confirmation", label)
			if action == "delete" || action == "repair" || action == "--fix" || subcmd == "config" {
				risk = "high"
			}
		} else if evalMode == "ask" {
			reason = "Ask for approval mode requires confirmation before running Harness CLI"
			risk = "low"
		}
		allowed, err := rt.promptUser(ctx, MidExecApprovalReq{
			Capability:      "exec",
			Target:          rawCmdStr,
			Reason:          reason,
			Risk:            risk,
			AccessMode:      rt.promptAccessMode(),
			ProposedRule:    nil,
			CanAllowSession: false,
			CanAllowAlways:  false,
		})
		if err != nil {
			return err
		}
		if !allowed {
			return &unish.AccessDenialError{
				Op:     unish.OpExec,
				Target: rawCmdStr,
				Reason: "permission denied by user",
			}
		}
		return nil
	}
	// Only direct qjs child-process spawns (which always pass through buildExecCmd +
	// ExtraChildEnv and propagate __INDIRECT_RUNTIME_JAIL_SPEC) may auto-allow selfExe
	// --js / --js-exec-direct. Shell invocations via unish strip __INDIRECT_* and must
	// NEVER take this shortcut.
	if allowSelfJS {
		if selfExe, eerr := os.Executable(); eerr == nil && selfExe != "" && binPath != "" && len(argv) >= 2 && (argv[1] == "--js" || argv[1] == "--js-exec-direct") {
			if sameBinaryPath(binPath, selfExe) || (len(argv) > 0 && sameBinaryPath(argv[0], selfExe)) {
				rawCmdStr := normalizeExecString(strings.Join(argv, " "))
				baseCmdStr := normalizeExecString(strings.Join(append([]string{baseProgName(binPath)}, argv[1:]...), " "))
				if eff, r := MatchRules(rules, "exec", rawCmdStr, rt.spec.Workspace); eff == "deny" {
					return &unish.AccessDenialError{
						Op:     unish.OpExec,
						Target: rawCmdStr,
						Reason: fmt.Sprintf("Command %q blocked by permission rule %q", rawCmdStr, r.Pattern),
					}
				}
				if baseCmdStr != "" && baseCmdStr != rawCmdStr {
					if eff, r := MatchRules(rules, "exec", baseCmdStr, rt.spec.Workspace); eff == "deny" {
						return &unish.AccessDenialError{
							Op:     unish.OpExec,
							Target: rawCmdStr,
							Reason: fmt.Sprintf("Command %q blocked by permission rule %q", rawCmdStr, r.Pattern),
						}
					}
				}
				if eff, r := MatchRules(rules, "tool", "run_code", rt.spec.Workspace); eff == "deny" {
					return &unish.AccessDenialError{
						Op:     unish.OpExec,
						Target: rawCmdStr,
						Reason: fmt.Sprintf("Blocked by permission rule %q", r.Pattern),
					}
				}
				if evalMode == "full" || evalMode == "auto" {
					return nil
				}
				if eff, _ := MatchRules(rules, "exec", rawCmdStr, rt.spec.Workspace); eff == "allow" {
					return nil
				}
				if baseCmdStr != "" {
					if eff, _ := MatchRules(rules, "exec", baseCmdStr, rt.spec.Workspace); eff == "allow" {
						return nil
					}
				}
				if eff, _ := MatchRules(rules, "tool", "run_code", rt.spec.Workspace); eff == "allow" {
					return nil
				}
			}
		}
	}
	evalScratchRoots := rt.spec.ExtraScratchRoots
	if rt.spec.HarnessAssistant && len(rt.spec.ExtraRoots) > 0 {
		evalScratchRoots = make([]string, 0, len(rt.spec.ExtraScratchRoots)+len(rt.spec.ExtraRoots))
		evalScratchRoots = append(evalScratchRoots, rt.spec.ExtraScratchRoots...)
		evalScratchRoots = append(evalScratchRoots, rt.spec.ExtraRoots...)
	}
	ev, explicitAllow := EvaluateExecArgvWithOptions(argv, nil, workDir, rt.spec.Workspace, rt.spec.BrainDir, evalMode, rt.spec.ProjectReadOnly, rules, ToolPolicyOptions{
		ExtraReadOnlyRoots:           rt.spec.ExtraReadOnlyRoots,
		ExtraScratchRoots:            evalScratchRoots,
		BlockedLoopbackPorts:         rt.spec.BlockedLoopbackPorts,
		HarnessAssistant:             rt.spec.HarnessAssistant,
		AllowedCLIExe:                rt.spec.AllowedCLIExe,
		SensitiveDaemonReadPolicy:    rt.spec.SensitiveDaemonReadPolicy,
		ShellPipeToInterpreterPolicy: rt.spec.ShellPipeToInterpreterPolicy,
	})
	if evalMode == "ask" && ev.Verdict == VerdictAllow && !explicitAllow {
		toolAllowed := false
		if req.Command != "run_code" {
			if eff, _ := MatchRules(rules, "tool", "bash", rt.spec.Workspace); eff == "allow" {
				toolAllowed = true
			}
		}
		if !toolAllowed {
			rawCmdStr := normalizeExecString(strings.Join(argv, " "))
			prop, canPersist := ProposeExecRule(argv)
			ev = PolicyEvaluation{
				Verdict: VerdictAsk,
				Meta: ToolApprovalMeta{
					Capability:      "exec",
					Target:          rawCmdStr,
					Reason:          "Ask for approval mode requires confirmation before running this command",
					Risk:            "low",
					AccessMode:      "ask",
					ProposedRule:    prop,
					CanAllowSession: canPersist,
					CanAllowAlways:  canPersist,
					CallGrants:      []PermissionRule{{Effect: "allow", Kind: "exec", Pattern: rawCmdStr}},
				},
			}
		}
	}
	switch ev.Verdict {
	case VerdictAllow:
		return nil
	case VerdictDeny:
		return &unish.AccessDenialError{
			Op:     unish.OpExec,
			Target: nonEmptyStr(ev.Meta.Target, binPath),
			Reason: nonEmptyStr(ev.Meta.Reason, "command blocked by permission policy"),
		}
	default:
		allowed, err := rt.promptUser(ctx, MidExecApprovalReq{
			Capability:           nonEmptyStr(ev.Meta.Capability, "exec"),
			Target:               nonEmptyStr(ev.Meta.Target, strings.Join(argv, " ")),
			Reason:               nonEmptyStr(ev.Meta.Reason, "Executing external command requires approval"),
			Risk:                 nonEmptyStr(ev.Meta.Risk, "medium"),
			AccessMode:           rt.promptAccessMode(),
			GuardKind:            ev.Meta.GuardKind,
			SensitiveDaemonGuard: ev.sensitiveDaemon || ev.Meta.SensitiveDaemonGuard,
			ShellPipeGuard:       ev.pipeCodeSink || ev.Meta.ShellPipeGuard,
			ProposedRule:         ev.Meta.ProposedRule,
			CanAllowSession:      ev.Meta.CanAllowSession,
			CanAllowAlways:       ev.Meta.CanAllowAlways,
		})
		if err != nil {
			return err
		}
		if !allowed {
			return &unish.AccessDenialError{
				Op:     unish.OpExec,
				Target: nonEmptyStr(ev.Meta.Target, binPath),
				Reason: "permission denied by user",
			}
		}
		return nil
	}
}

func isDangerousLoaderEnv(upper string) bool {
	return isDangerousExecEnvVar(upper)
}

func isDangerousExecEnvVar(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if upper == "" {
		return false
	}
	if strings.HasPrefix(upper, "LD_") || strings.HasPrefix(upper, "_LD_") || strings.HasPrefix(upper, "DYLD_") {
		return true
	}
	if strings.HasPrefix(upper, "GIT_CONFIG_KEY_") || strings.HasPrefix(upper, "GIT_CONFIG_VALUE_") {
		return true
	}
	if strings.HasPrefix(upper, "CARGO_TARGET_") && strings.HasSuffix(upper, "_RUNNER") {
		return true
	}
	switch upper {
	case "BASH_ENV", "ENV", "CDPATH", "NODE_OPTIONS", "PROMPT_COMMAND",
		"GIT_EXTERNAL_DIFF", "GIT_SSH_COMMAND", "GIT_SSH", "GIT_EXEC_PATH",
		"GIT_ASKPASS", "GIT_PROXY_COMMAND", "GIT_TEMPLATE_DIR", "GIT_EDITOR",
		"GIT_SEQUENCE_EDITOR", "GIT_PAGER", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT",
		"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG", "GIT_DIR",
		"GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_INDEX_FILE",
		"GOFLAGS", "GOENV", "RUSTC_WRAPPER", "RUSTC_WORKSPACE_WRAPPER",
		"PYTHONPATH", "PYTHONSTARTUP", "PYTHONHOME", "PYTEST_ADDOPTS",
		"PERL5OPT", "PERL5LIB", "PERLLIB", "RUBYOPT", "RUBYLIB",
		"NODE_REPL_EXTERNAL_MODULE",
		"SHELLOPTS", "BASHOPTS", "OPENSSL_CONF", "OPENSSL_ENGINES", "OPENSSL_MODULES",
		"GCONV_PATH", "LOCPATH", "HOSTALIASES", "LESSOPEN", "LESSCLOSE",
		"SSH_ASKPASS", "SSH_ASKPASS_REQUIRE", "SUDO_ASKPASS":
		return true
	}
	return false
}

func sameBinaryPath(a, b string) bool {
	if sameCleanOSPath(a, b) {
		return true
	}
	ca, errA := canonicalOrParent(a)
	cb, errB := canonicalOrParent(b)
	if errA == nil && errB == nil && ca != "" && cb != "" {
		return sameCleanOSPath(ca, cb)
	}
	return false
}

// ExecShell runs script inside an embedded unish.Session wired to rt's Jail and
// PolicyCapabilityHook, streaming stdout/stderr live and closing the session on exit.
func (rt *PolicyRuntime) ExecShell(
	ctx context.Context,
	script string,
	cwd string,
	env []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	workDir := strings.TrimSpace(cwd)
	if workDir == "" {
		workDir = rt.spec.Workspace
	}
	if workDir == "" {
		workDir, _ = os.Getwd()
	}

	// Enforce pipeline-level AST security guards (pipe-to-interpreter, sensitive
	// daemon path reads/writes, explicit deny/ask rules) before executing shell
	// scripts invoked via run_code ($ / child_process.exec) or direct ExecShell.
	if trimmedScript := strings.TrimSpace(script); trimmedScript != "" {
		evalScratchRoots := rt.spec.ExtraScratchRoots
		if rt.spec.HarnessAssistant && len(rt.spec.ExtraRoots) > 0 {
			evalScratchRoots = make([]string, 0, len(rt.spec.ExtraScratchRoots)+len(rt.spec.ExtraRoots))
			evalScratchRoots = append(evalScratchRoots, rt.spec.ExtraScratchRoots...)
			evalScratchRoots = append(evalScratchRoots, rt.spec.ExtraRoots...)
		}
		evalMode := rt.spec.AccessMode
		if evalMode == "" {
			evalMode = "auto"
		}
		ev := EvaluateShellCommandWithOptions(
			trimmedScript, workDir, rt.spec.Workspace, rt.spec.BrainDir, evalMode,
			rt.spec.ProjectReadOnly, rt.effectiveRules(),
			ToolPolicyOptions{
				ExtraReadOnlyRoots:           rt.spec.ExtraReadOnlyRoots,
				ExtraScratchRoots:            evalScratchRoots,
				BlockedLoopbackPorts:         rt.spec.BlockedLoopbackPorts,
				HarnessAssistant:             rt.spec.HarnessAssistant,
				AllowedCLIExe:                rt.spec.AllowedCLIExe,
				SensitiveDaemonReadPolicy:    rt.spec.SensitiveDaemonReadPolicy,
				ShellPipeToInterpreterPolicy: rt.spec.ShellPipeToInterpreterPolicy,
			},
		)
		if ev.Verdict == VerdictDeny {
			denialErr := &unish.AccessDenialError{
				Op:     unish.OpExec,
				Target: nonEmptyStr(ev.Meta.Target, ClipLabel(trimmedScript)),
				Reason: nonEmptyStr(ev.Meta.Reason, "shell command blocked by permission policy"),
			}
			if stderr != nil {
				_, _ = fmt.Fprintf(stderr, "%v\n", denialErr)
			}
			return 1, denialErr
		}
		if ev.Verdict == VerdictAsk && (ev.pipeCodeSink || ev.sensitiveDaemon || ev.explicitRuleAsk) {
			preApproved := false
			if rt.spec.PreApprovedScript != "" && trimmedScript == rt.spec.PreApprovedScript {
				rt.apprMu.Lock()
				if !rt.preApprovedConsumed {
					rt.preApprovedConsumed = true
					preApproved = true
				}
				rt.apprMu.Unlock()
			}
			if !preApproved {
				target := nonEmptyStr(ev.Meta.Target, ClipLabel(trimmedScript))
				if ev.Meta.Capability == "fs_read" && ev.Meta.Target != "" && !filepath.IsAbs(ev.Meta.Target) {
					target = resolvePathForPolicy(workDir, expandHomePrefix(ev.Meta.Target))
				}
				allowed, perr := rt.promptUser(ctx, MidExecApprovalReq{
					Capability:           nonEmptyStr(ev.Meta.Capability, "exec"),
					Target:               target,
					Reason:               nonEmptyStr(ev.Meta.Reason, "Shell command requires approval"),
					Risk:                 nonEmptyStr(ev.Meta.Risk, "high"),
					AccessMode:           rt.promptAccessMode(),
					GuardKind:            ev.Meta.GuardKind,
					SensitiveDaemonGuard: ev.sensitiveDaemon || ev.Meta.SensitiveDaemonGuard,
					ShellPipeGuard:       ev.pipeCodeSink || ev.Meta.ShellPipeGuard,
					ProposedRule:         ev.Meta.ProposedRule,
					CanAllowSession:      ev.Meta.CanAllowSession,
					CanAllowAlways:       ev.Meta.CanAllowAlways,
				})
				if perr != nil {
					if stderr != nil {
						_, _ = fmt.Fprintf(stderr, "%v\n", perr)
					}
					return 1, perr
				}
				if !allowed {
					denialErr := &unish.AccessDenialError{
						Op:     unish.OpExec,
						Target: nonEmptyStr(ev.Meta.Target, ClipLabel(trimmedScript)),
						Reason: "permission denied by user",
					}
					if stderr != nil {
						_, _ = fmt.Fprintf(stderr, "%v\n", denialErr)
					}
					return 1, denialErr
				}
			}
		}
	}

	cleanEnv := rt.PrepareEnv(env)
	if stdin == nil {
		stdin = strings.NewReader("")
	}

	sess, err := unish.NewSession(
		unish.WithWorkDir(workDir),
		unish.WithInheritEnv(false),
		unish.WithEnv(cleanEnv),
		unish.WithJail(rt.jail),
		unish.WithHook(rt.hook),
	)
	if err != nil {
		if stderr != nil {
			_, _ = fmt.Fprintf(stderr, "unish: %v\n", err)
		}
		return 1, err
	}
	defer func() { _ = sess.Close() }()

	res, execErr := sess.ExecWith(ctx, script, unish.ExecOptions{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	})
	if res != nil {
		if execErr != nil && res.ExitCode == 0 {
			if errors.Is(execErr, context.Canceled) {
				return 130, execErr
			}
			return 1, execErr
		}
		return res.ExitCode, execErr
	}
	if execErr != nil {
		if errors.Is(execErr, context.Canceled) {
			return 130, execErr
		}
		return 1, execErr
	}
	return 0, nil
}

// QJSOptions augments base with rt's live CheckAccess, DialContext, Listen,
// ListenPacket, ShellExec, TmpDir, and child-VM JailRoots/ReadOnlyRoots hooks.
func (rt *PolicyRuntime) QJSOptions(base qjs.ScriptOptions) qjs.ScriptOptions {
	if rt == nil {
		return base
	}
	out := base
	if out.TmpDir == "" && rt.spec.TmpDir != "" {
		out.TmpDir = rt.spec.TmpDir
	}
	brainEnv := rt.brainDirEnvValue()
	scratchEnv := rt.swarmScratchEnvValue()
	if rt.spec.TmpDir != "" || brainEnv != "" || scratchEnv != "" || rt.spec.AccessMode != "full" {
		srcEnv := out.Env
		if srcEnv == nil {
			raw := os.Environ()
			srcEnv = make(map[string]string, len(raw))
			for _, kv := range raw {
				if idx := strings.IndexByte(kv, '='); idx > 0 {
					srcEnv[kv[:idx]] = kv[idx+1:]
				}
			}
		}
		envCopy := make(map[string]string, len(srcEnv)+5)
		for k, v := range srcEnv {
			upper := strings.ToUpper(strings.TrimSpace(k))
			if strings.HasPrefix(upper, "__INDIRECT_") && !isQJSBootstrapEnvKey(upper) {
				continue
			}
			if rt.spec.AccessMode != "full" {
				if isDangerousLoaderEnv(upper) || (isDaemonSecretEnvKey(k) && !(rt.spec.HarnessAssistant && isHarnessAdminEnvKey(k))) {
					continue
				}
				v = sanitizeProxyEnvVal(k, v)
				if upper == "PATH" {
					v = rt.sanitizePathEnvValue(v, rt.spec.Workspace)
				}
			}
			if rt.spec.TmpDir != "" && (upper == "TMPDIR" || upper == "TEMP" || upper == "TMP") {
				continue
			}
			if brainEnv != "" && matchesEnvKeyName(k, upper, "BRAIN_DIR") {
				continue
			}
			if scratchEnv != "" && matchesEnvKeyName(k, upper, "SWARM_SCRATCH") {
				continue
			}
			envCopy[k] = v
		}
		if rt.spec.TmpDir != "" {
			envCopy["TMPDIR"] = rt.spec.TmpDir
			envCopy["TEMP"] = rt.spec.TmpDir
			envCopy["TMP"] = rt.spec.TmpDir
		}
		if brainEnv != "" {
			envCopy["BRAIN_DIR"] = brainEnv
		}
		if scratchEnv != "" {
			envCopy["SWARM_SCRATCH"] = scratchEnv
		}
		out.Env = envCopy
	}
	if rt.spec.AccessMode != "full" && len(out.JailRoots) == 0 {
		for _, r := range []string{rt.spec.Workspace, rt.spec.BrainDir, rt.spec.TmpDir} {
			if r != "" {
				out.JailRoots = append(out.JailRoots, r)
			}
		}
		out.JailRoots = append(out.JailRoots, rt.spec.ExtraRoots...)
		out.JailRoots = append(out.JailRoots, rt.spec.ExtraScratchRoots...)
	}
	if rt.spec.ProjectReadOnly && len(out.ReadOnlyRoots) == 0 {
		if rt.spec.Workspace != "" {
			out.ReadOnlyRoots = append(out.ReadOnlyRoots, rt.spec.Workspace)
		}
		out.ReadOnlyRoots = append(out.ReadOnlyRoots, rt.spec.ReadOnlyRoots...)
	}
	if len(rt.spec.ExtraReadOnlyRoots) > 0 {
		out.ReadOnlyRoots = append(out.ReadOnlyRoots, rt.spec.ExtraReadOnlyRoots...)
	}
	if len(out.FSReadRoots) == 0 && len(rt.spec.FSReadScopes) > 0 {
		out.FSReadRoots = append([]string(nil), rt.spec.FSReadScopes...)
	}
	if len(out.FSWriteRoots) == 0 && len(rt.spec.FSWriteScopes) > 0 {
		out.FSWriteRoots = append([]string(nil), rt.spec.FSWriteScopes...)
	}
	if len(out.NetAllow) == 0 && len(rt.spec.NetAllow) > 0 {
		out.NetAllow = append([]string(nil), rt.spec.NetAllow...)
	}

	out.CheckAccess = func(ctx context.Context, kind, target string, argv []string) error {
		switch kind {
		case "fs_read":
			return rt.hook.CheckAccess(ctx, unish.AccessRequest{
				Op:      unish.OpRead,
				Command: "run_code",
				Path:    target,
				RawPath: target,
			})
		case "fs_write":
			return rt.hook.CheckAccess(ctx, unish.AccessRequest{
				Op:      unish.OpWrite,
				Command: "run_code",
				Path:    target,
				RawPath: target,
			})
		case "net":
			host, port := parseNetHostPort(target)
			resolvedIP := ""
			if len(argv) > 0 && strings.TrimSpace(argv[0]) != "" {
				origHost, origPort := parseNetHostPort(argv[0])
				if origHost != "" {
					resolvedIP = host
					host = origHost
					if port == 0 {
						port = origPort
					}
				}
			}
			return rt.hook.CheckAccess(ctx, unish.AccessRequest{
				Op:         unish.OpNetConnect,
				Command:    "run_code",
				Proto:      "tcp",
				Host:       host,
				Port:       port,
				ResolvedIP: resolvedIP,
			})
		case "net_listen":
			host, port := parseNetHostPort(target)
			return rt.hook.CheckAccess(ctx, unish.AccessRequest{
				Op:      unish.OpNetListen,
				Command: "run_code",
				Proto:   "tcp",
				Host:    host,
				Port:    port,
			})
		case "exec":
			return rt.checkExecAccess(ctx, unish.AccessRequest{
				Op:      unish.OpExec,
				Command: "run_code",
				Path:    target,
				RawPath: target,
				Binary:  target,
				Argv:    argv,
				WorkDir: out.CWD,
			}, true)
		default:
			return &unish.AccessDenialError{
				Op:     unish.AccessOp(kind),
				Target: target,
				Reason: "unsupported capability kind",
			}
		}
	}
	out.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return rt.hook.DialContext(ctx, "run_code", network, addr)
	}
	out.Listen = func(ctx context.Context, network, addr string) (net.Listener, error) {
		return rt.hook.Listen(ctx, "run_code", network, addr)
	}
	out.ListenPacket = func(ctx context.Context, network, addr string) (net.PacketConn, error) {
		return rt.hook.ListenPacket(ctx, "run_code", network, addr)
	}
	out.ShellExec = func(ctx context.Context, cmd, cwd string, env []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
		return rt.ExecShell(ctx, cmd, cwd, env, stdin, stdout, stderr)
	}
	out.ExtraChildEnv = func() map[string]string {
		snap := rt.SnapshotSpec()
		b, err := json.Marshal(snap)
		if err != nil {
			return nil
		}
		return map[string]string{
			EnvRuntimeJailSpec: string(b),
		}
	}
	return out
}

// SnapshotSpec returns a copy of rt's RuntimeJailSpec including all live
// session/always permission rules accrued during execution.
func (rt *PolicyRuntime) SnapshotSpec() RuntimeJailSpec {
	if rt == nil {
		return RuntimeJailSpec{}
	}
	snap := rt.spec
	snap.Rules = rt.effectiveRules()
	snap.CallGrants = nil
	snap.PreApprovedScript = ""
	return snap
}

func parseInheritedEnvPathList(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var arr []string
		if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
			out := make([]string, 0, len(arr))
			for _, p := range arr {
				if p = strings.TrimSpace(p); p != "" {
					out = append(out, p)
				}
			}
			return out
		}
	}
	var out []string
	for _, p := range filepath.SplitList(raw) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseInheritedEnvCommaList(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var arr []string
		if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
			out := make([]string, 0, len(arr))
			for _, p := range arr {
				if p = strings.TrimSpace(p); p != "" {
					out = append(out, p)
				}
			}
			return out
		}
	}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// PolicyRuntimeFromProcessEnv reads and clears inherited __INDIRECT_* sandbox
// environment variables for child --js and --js-exec-direct processes, returning
// a live fail-closed *PolicyRuntime (when EnvRuntimeJailSpec is set) and base
// qjs.ScriptOptions. Any malformed EnvRuntimeJailSpec fails closed with an error.
func PolicyRuntimeFromProcessEnv() (*PolicyRuntime, qjs.ScriptOptions, error) {
	rawSpec, hasSpec := os.LookupEnv(EnvRuntimeJailSpec)
	jailRoots := parseInheritedEnvPathList(os.Getenv("__INDIRECT_JAIL_ROOTS"))
	readOnlyRoots := parseInheritedEnvPathList(os.Getenv("__INDIRECT_READONLY_ROOTS"))
	fsReadRoots := parseInheritedEnvPathList(os.Getenv("__INDIRECT_FS_READ_ROOTS"))
	fsWriteRoots := parseInheritedEnvPathList(os.Getenv("__INDIRECT_FS_WRITE_ROOTS"))
	netAllow := parseInheritedEnvCommaList(os.Getenv("__INDIRECT_NET_ALLOW"))
	tmpDir := strings.TrimSpace(os.Getenv("__INDIRECT_TMPDIR"))

	_ = os.Unsetenv(EnvRuntimeJailSpec)
	_ = os.Unsetenv("__INDIRECT_JAIL_ROOTS")
	_ = os.Unsetenv("__INDIRECT_READONLY_ROOTS")
	_ = os.Unsetenv("__INDIRECT_FS_READ_ROOTS")
	_ = os.Unsetenv("__INDIRECT_FS_WRITE_ROOTS")
	_ = os.Unsetenv("__INDIRECT_NET_ALLOW")
	_ = os.Unsetenv("__INDIRECT_TMPDIR")

	base := qjs.ScriptOptions{
		TmpDir:        tmpDir,
		JailRoots:     jailRoots,
		ReadOnlyRoots: readOnlyRoots,
		FSReadRoots:   fsReadRoots,
		FSWriteRoots:  fsWriteRoots,
		NetAllow:      netAllow,
	}
	if !hasSpec {
		return nil, base, nil
	}
	specStr := strings.TrimSpace(rawSpec)
	if specStr == "" {
		return nil, base, fmt.Errorf("empty %s", EnvRuntimeJailSpec)
	}
	var spec RuntimeJailSpec
	if err := json.Unmarshal([]byte(specStr), &spec); err != nil {
		return nil, base, fmt.Errorf("invalid %s: %w", EnvRuntimeJailSpec, err)
	}
	rt, err := NewPolicyRuntime(spec, os.Environ(), nil)
	if err != nil {
		return nil, base, err
	}
	return rt, rt.QJSOptions(base), nil
}

// CheckScriptFileRead validates read permission for filePath against rt's
// live capability hook and scoped read/jail roots before loading script source.
func (rt *PolicyRuntime) CheckScriptFileRead(filePath string) error {
	if rt == nil {
		return nil
	}
	roRoots := append([]string(nil), rt.spec.ReadOnlyRoots...)
	roRoots = append(roRoots, rt.spec.ExtraReadOnlyRoots...)
	opts := qjs.ScriptOptions{
		TmpDir:        rt.spec.TmpDir,
		FSReadRoots:   rt.spec.FSReadScopes,
		ReadOnlyRoots: roRoots,
	}
	return CheckScriptFileRead(context.Background(), rt, opts, filePath)
}

// isStrictlyInsideCanonicalDir reports whether filePath is an existing regular
// non-symlink file whose canonical resolved path sits strictly inside canonical dir.
func isStrictlyInsideCanonicalDir(filePath, dir string) bool {
	if strings.TrimSpace(filePath) == "" || strings.TrimSpace(dir) == "" {
		return false
	}
	linfo, err := os.Lstat(filePath)
	if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return false
	}
	canonFile, err := filepath.EvalSymlinks(filePath)
	if err != nil {
		return false
	}
	canonDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	canonFile = filepath.Clean(canonFile)
	canonDir = filepath.Clean(canonDir)
	if sameCleanOSPath(canonFile, canonDir) {
		return false
	}
	return isUnderCleanOSPath(canonDir, canonFile)
}

// CheckScriptFileRead validates read permission against rt or fallback JailRoots/FSReadRoots
// BEFORE a child --js or --js-exec-direct entrypoint reads a script file from disk.
func CheckScriptFileRead(ctx context.Context, rt *PolicyRuntime, opts qjs.ScriptOptions, filePath string) error {
	filePath = normalizePlatformPath(filePath)
	absPath := filePath
	if a, err := filepath.Abs(filePath); err == nil {
		absPath = a
	}
	if rt != nil && rt.hook != nil {
		cwd, _ := os.Getwd()
		if err := rt.hook.CheckAccess(ctx, unish.AccessRequest{
			Op:      unish.OpRead,
			Command: "run_code",
			Path:    absPath,
			RawPath: filePath,
			WorkDir: cwd,
		}); err != nil {
			return fmt.Errorf("EACCES: %w", err)
		}
	}
	if opts.CheckAccess != nil && rt == nil {
		if err := opts.CheckAccess(ctx, "fs_read", absPath, nil); err != nil {
			return err
		}
	}
	canon, err := canonicalOrParent(absPath)
	if err != nil {
		canon = filepath.Clean(absPath)
	}
	if len(opts.FSReadRoots) > 0 {
		if len(opts.FSReadRoots) == 1 && opts.FSReadRoots[0] == "__NONE__" {
			return fmt.Errorf("EACCES: permission denied, open '%s'", filePath)
		}
		allowed := false
		for _, r := range opts.FSReadRoots {
			if r == "" || r == "__NONE__" {
				continue
			}
			rc, rerr := canonicalOrParent(r)
			if rerr != nil {
				rc = filepath.Clean(r)
			}
			if isUnderCleanOSPath(rc, canon) {
				allowed = true
				break
			}
		}
		if !allowed {
			return fmt.Errorf("EACCES: permission denied, open '%s'", filePath)
		}
	}
	if len(opts.JailRoots) > 0 {
		allowed := false
		for _, r := range opts.JailRoots {
			if r == "" {
				continue
			}
			rc, rerr := canonicalOrParent(r)
			if rerr != nil {
				rc = filepath.Clean(r)
			}
			if isUnderCleanOSPath(rc, canon) {
				allowed = true
				break
			}
		}
		if !allowed {
			for _, r := range opts.ReadOnlyRoots {
				if r == "" {
					continue
				}
				rc, rerr := canonicalOrParent(r)
				if rerr != nil {
					rc = filepath.Clean(r)
				}
				if isUnderCleanOSPath(rc, canon) {
					allowed = true
					break
				}
			}
		}
		if !allowed {
			return fmt.Errorf("EACCES: permission denied, open '%s'", filePath)
		}
	}
	return nil
}

func parseNetHostPort(target string) (string, int) {
	s := strings.TrimSpace(target)
	if h, pStr, err := net.SplitHostPort(s); err == nil {
		p, _ := strconv.Atoi(pStr)
		return strings.Trim(h, "[]"), p
	}
	return strings.Trim(s, "[]"), 0
}

func formatNetTarget(host string, port int) string {
	h := strings.TrimSpace(host)
	if port > 0 && h != "" {
		return net.JoinHostPort(h, strconv.Itoa(port))
	}
	return h
}

func nonEmptyStr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func sameCleanOSPath(a, b string) bool {
	ca := filepath.Clean(normalizePlatformPath(a))
	cb := filepath.Clean(normalizePlatformPath(b))
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func isUnderCleanOSPath(root, target string) bool {
	r := filepath.Clean(normalizePlatformPath(root))
	t := filepath.Clean(normalizePlatformPath(target))
	if runtime.GOOS == "windows" {
		r = strings.ToLower(r)
		t = strings.ToLower(t)
	}
	if r == t {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(r, sep) {
		r += sep
	}
	return strings.HasPrefix(t, r)
}

func argvTargetsControlPort(argv []string, port int) bool {
	if port <= 0 || len(argv) == 0 {
		return false
	}
	for _, arg := range argv {
		if containsColonPortValue(arg, port) || urlTargetsPort(arg, port) {
			return true
		}
	}
	unwrapped, _ := unwrapExecArgv(argv)
	checkArgv := argv
	if len(unwrapped) > 0 {
		checkArgv = unwrapped
	}
	bin := baseProgName(checkArgv[0])
	if isNetworkOrScriptExecBinary(bin) {
		for _, arg := range checkArgv[1:] {
			if containsNumericPortToken(arg, port) {
				return true
			}
		}
	}
	return false
}

func urlTargetsPort(raw string, port int) bool {
	s := strings.TrimSpace(raw)
	if !strings.Contains(s, "://") {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u.Port() == "" {
		return false
	}
	return matchesNumericPortLiteral(u.Port(), port)
}

func containsColonPortValue(s string, port int) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != ':' || i+1 >= len(s) {
			continue
		}
		tok, end := scanNumericLiteral(s, i+1)
		if tok == "" {
			continue
		}
		if end < len(s) && isASCIIAlphaOrUnderscore(s[end]) {
			continue
		}
		if matchesNumericPortLiteral(tok, port) {
			return true
		}
	}
	return false
}

func containsNumericPortToken(s string, port int) bool {
	i := 0
	for i < len(s) {
		if s[i] < '0' || s[i] > '9' {
			i++
			continue
		}
		prevBad := i > 0 && (isASCIIAlphaOrUnderscore(s[i-1]) || s[i-1] == '.')
		tok, end := scanNumericLiteral(s, i)
		if tok == "" {
			i++
			continue
		}
		nextBad := end < len(s) && (isASCIIAlphaOrUnderscore(s[end]) || s[end] == '.')
		if !prevBad && !nextBad && matchesNumericPortLiteral(tok, port) {
			return true
		}
		i = end
	}
	return false
}

func scanNumericLiteral(s string, start int) (string, int) {
	if start >= len(s) || s[start] < '0' || s[start] > '9' {
		return "", start
	}
	if s[start] == '0' && start+2 < len(s) {
		switch s[start+1] {
		case 'x', 'X':
			end := start + 2
			for end < len(s) && isASCIIHex(s[end]) {
				end++
			}
			if end > start+2 {
				return s[start:end], end
			}
		case 'o', 'O':
			end := start + 2
			for end < len(s) && s[end] >= '0' && s[end] <= '7' {
				end++
			}
			if end > start+2 {
				return s[start:end], end
			}
		}
	}
	end := start
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	return s[start:end], end
}

func matchesNumericPortLiteral(tok string, port int) bool {
	if tok == "" || port <= 0 {
		return false
	}
	if len(tok) > 2 && (strings.HasPrefix(tok, "0x") || strings.HasPrefix(tok, "0X")) {
		if v, err := strconv.ParseInt(tok[2:], 16, 32); err == nil && int(v) == port {
			return true
		}
		return false
	}
	if len(tok) > 2 && (strings.HasPrefix(tok, "0o") || strings.HasPrefix(tok, "0O")) {
		if v, err := strconv.ParseInt(tok[2:], 8, 32); err == nil && int(v) == port {
			return true
		}
		return false
	}
	if v, err := strconv.Atoi(tok); err == nil && v == port {
		return true
	}
	if len(tok) > 1 && tok[0] == '0' {
		if v, err := strconv.ParseInt(tok[1:], 8, 32); err == nil && int(v) == port {
			return true
		}
	}
	return false
}

func isASCIIAlphaOrUnderscore(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isASCIIHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isNetworkOrScriptExecBinary(bin string) bool {
	switch bin {
	case "curl", "wget", "nc", "ncat", "netcat", "socat", "telnet", "openssl",
		"ssh", "scp", "sftp", "python", "python3", "python2", "node", "bun", "deno",
		"perl", "ruby", "php", "powershell", "pwsh", "cmd", "busybox",
		"sh", "bash", "zsh", "dash", "ksh", "ash", "unish":
		return true
	default:
		return strings.HasPrefix(bin, "python3.")
	}
}
