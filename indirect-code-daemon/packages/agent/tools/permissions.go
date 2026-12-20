package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// PermissionSet is the local-runtime permission contract for an agent.
type PermissionSet struct {
	FS struct {
		Read  []string `json:"read"`
		Write []string `json:"write"`
	} `json:"fs"`
	Bash struct {
		Mode  string   `json:"mode"`
		Allow []string `json:"allow"`
	} `json:"bash"`
	Net struct {
		Allow []string `json:"allow"`
	} `json:"net"`
	Env struct {
		Read []string `json:"read"`
	} `json:"env"`
}

// Expand resolves manifest variables into absolute local paths.
func (p PermissionSet) Expand(workspace, agentData string) PermissionSet {
	expand := func(s string) string {
		s = strings.ReplaceAll(s, "${workspace}", workspace)
		s = strings.ReplaceAll(s, "${agent_data}", agentData)
		s = normalizePlatformPath(s)
		if !filepath.IsAbs(s) && s != "" {
			s = filepath.Join(workspace, s)
		}
		return s
	}
	// Clone the slices before expanding them. PermissionSet is copied by value,
	// but slices otherwise still alias the manifest and repeated expansion (for
	// example after /cd) would mutate the original declaration.
	p.FS.Read = append([]string(nil), p.FS.Read...)
	p.FS.Write = append([]string(nil), p.FS.Write...)
	for i, v := range p.FS.Read {
		p.FS.Read[i] = expand(v)
	}
	for i, v := range p.FS.Write {
		p.FS.Write[i] = expand(v)
	}
	return p
}

func (s *Sandbox) SetPermissions(p *PermissionSet) {
	if s == nil {
		return
	}
	s.Permissions = p
}

const deniedScopeSentinel = "__NONE__"

// FSReadScopes returns the scoped filesystem read roots when a PermissionSet is
// attached to the sandbox (or []string{"__NONE__"} when read is empty/denied).
// Returns nil when no PermissionSet is active.
func (s *Sandbox) FSReadScopes() []string {
	if s == nil || s.Permissions == nil {
		return nil
	}
	if len(s.Permissions.FS.Read) == 0 {
		return []string{deniedScopeSentinel}
	}
	return append([]string(nil), s.Permissions.FS.Read...)
}

// FSWriteScopes returns the scoped filesystem write roots when a PermissionSet
// is attached to the sandbox (or []string{"__NONE__"} when write is empty/denied).
// Returns nil when no PermissionSet is active.
func (s *Sandbox) FSWriteScopes() []string {
	if s == nil || s.Permissions == nil {
		return nil
	}
	if len(s.Permissions.FS.Write) == 0 {
		return []string{deniedScopeSentinel}
	}
	return append([]string(nil), s.Permissions.FS.Write...)
}

// NetAllowScopes returns the allowed network hosts when a PermissionSet is
// attached to the sandbox (or []string{"__NONE__"} when net.allow is empty).
// Returns nil when no PermissionSet is active.
func (s *Sandbox) NetAllowScopes() []string {
	if s == nil || s.Permissions == nil {
		return nil
	}
	if len(s.Permissions.Net.Allow) == 0 {
		return []string{deniedScopeSentinel}
	}
	return append([]string(nil), s.Permissions.Net.Allow...)
}

// CheckNetHost verifies that host is permitted by s.Permissions.Net.Allow.
// No-op when s.Permissions is nil.
func (s *Sandbox) CheckNetHost(host string) error {
	if s == nil || s.Permissions == nil {
		return nil
	}
	if len(s.Permissions.Net.Allow) == 0 {
		return fmt.Errorf("permission denied: this agent has no network permission")
	}
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return fmt.Errorf("permission denied: empty network host")
	}
	bareHost := h
	if idx := strings.LastIndexByte(h, ':'); idx > 0 && !strings.Contains(h[:idx], ":") {
		bareHost = h[:idx]
	}
	bareHost = strings.Trim(bareHost, "[]")
	for _, pat := range s.Permissions.Net.Allow {
		p := strings.ToLower(strings.TrimSpace(pat))
		if p == "" {
			continue
		}
		if p == "*" || p == h || p == bareHost {
			return nil
		}
		if strings.HasPrefix(p, "*.") && strings.HasSuffix(bareHost, p[1:]) {
			return nil
		}
	}
	return fmt.Errorf("permission denied: network host %q is outside declared allowlist", host)
}

func (s *Sandbox) CheckReadPath(path string) error {
	path = normalizePlatformPath(path)
	if s != nil {
		target, tErr := canonicalOrParent(path)
		if isAdminIPCFilePath(path) || (tErr == nil && isAdminIPCFilePath(target)) {
			return fmt.Errorf("permission denied: %q is a hard-blocked daemon secret path", path)
		}
		inReadOnlyAny := s.isUnderReadOnlyExtraRaw(path) || (tErr == nil && s.isUnderReadOnlyExtra(target))
		inExtraAny := s.isUnderExtraRootRaw(path) || (tErr == nil && s.isUnderExtraRoot(target))
		if (s.IsHarnessAssistant() || inExtraAny || inReadOnlyAny) &&
			(IsHardBlockedDaemonSecretPath(path) || (tErr == nil && IsHardBlockedDaemonSecretPath(target))) {
			return fmt.Errorf("permission denied: %q is a hard-blocked daemon secret path", path)
		}
		if s.isUnderReadOnlyExtraRaw(path) && (tErr != nil || !s.isUnderReadOnlyExtra(target)) {
			return fmt.Errorf("permission denied: path %q escapes read-only root", path)
		}
		if s.isUnderScratchRaw(path) && (tErr != nil || !s.isUnderScratch(target)) {
			return fmt.Errorf("permission denied: path %q escapes scratch root", path)
		}
		if tErr == nil && s.isUnderReadOnlyExtra(target) && (s.isUnderReadOnlyExtraRaw(path) || !IsSensitiveDaemonPath(path)) {
			// Respect explicit fs_read deny rules even inside read-only extra roots.
			if s.isInteractive() {
				if eff, r := MatchRules(s.EffectiveRules(), "fs_read", target, s.Root); eff == "deny" {
					return fmt.Errorf("permission denied: read %q blocked by rule %q", path, r.Pattern)
				}
			}
			if s.Permissions == nil {
				return nil
			}
			if len(s.Permissions.FS.Read) == 0 {
				return fmt.Errorf("permission denied: this agent has no filesystem read permission")
			}
			return checkScopedPath("read", path, s.Permissions.FS.Read)
		}
		inExtra := tErr == nil && s.isUnderExtraRoot(target) && s.isUnderExtraRootRaw(path)
		if !inExtra && (IsSensitiveDaemonPath(path) || (tErr == nil && IsSensitiveDaemonPath(target))) {
			switch s.SensitiveDaemonReadPolicy() {
			case "deny":
				return fmt.Errorf("permission denied: reading protected daemon path %q is denied by host security settings", path)
			case "allow":
				// Extra sensitive-daemon read guard disabled by host setting;
				// fall through to explicit fs_read rules and workspace sandbox checks.
			default:
				if !s.hasActiveCallReadGrant(path, target) {
					return fmt.Errorf("permission denied: reading protected daemon path %q requires explicit one-time approval", path)
				}
			}
		}
	}
	if s != nil && s.isInteractive() {
		locked := s.Locked()
		rules := s.EffectiveRules()
		hasReadRules := false
		for _, r := range rules {
			if r.Kind == "fs_read" || r.Kind == "*" {
				hasReadRules = true
				break
			}
		}
		if !locked && !hasReadRules && s.Permissions == nil {
			return nil
		}
		target, err := canonicalOrParent(path)
		if err != nil {
			return fmt.Errorf("sandbox path: %w", err)
		}
		if eff, r := MatchRules(rules, "fs_read", target, s.Root); eff == "deny" {
			return fmt.Errorf("permission denied: read %q blocked by rule %q", path, r.Pattern)
		} else {
			inWs := s.Root != "" && (isUnderWorkspacePath(s.Root, target) || isUnderWorkspacePath(s.Root, path))
			prot, protReason := IsProtectedWorkspacePath(s.Root, path, false)
			isProtInWs := inWs && prot
			allowedByRule := eff == "allow" && allowsPathByRule(rules, "fs_read", target, s.Root, isProtInWs)
			if !allowedByRule && eff != "ask" {
				if weff, _ := MatchRules(rules, "fs_write", target, s.Root); weff == "allow" && allowsPathByRule(rules, "fs_write", target, s.Root, isProtInWs) {
					allowedByRule = true
				}
			}
			if !allowedByRule && locked {
				if prot {
					return fmt.Errorf("Restricted to workspace: %s", protReason)
				}
				rootAbs, rerr := canonical(s.Root)
				if rerr != nil {
					return fmt.Errorf("sandbox root: %w", rerr)
				}
				if !s.isAllowed(rootAbs, target) {
					return fmt.Errorf("Restricted to workspace: path %q is outside workspace root %q (switch to Full access to allow)", path, s.Root)
				}
			}
		}
	} else if err := s.CheckPath(path); err != nil {
		return err
	}
	if s == nil || s.Permissions == nil {
		return nil
	}
	if len(s.Permissions.FS.Read) == 0 {
		return fmt.Errorf("permission denied: this agent has no filesystem read permission")
	}
	return checkScopedPath("read", path, s.Permissions.FS.Read)
}

// CheckWalkedReadEntry validates a filesystem entry discovered during a
// filepath.WalkDir rooted at an ALREADY canonicalized and CheckReadPath-verified
// directory. Non-symlink entries inherit root confinement without repeating
// expensive per-file EvalSymlinks calls (50k+ files on Windows NTFS), while
// symlinks still go through full canonical CheckReadPath validation.
func (s *Sandbox) CheckWalkedReadEntry(path string, d os.DirEntry) error {
	if s == nil {
		return nil
	}
	path = normalizePlatformPath(path)
	if d != nil && d.Type()&os.ModeSymlink != 0 {
		return s.CheckReadPath(path)
	}
	if isAdminIPCFilePath(path) {
		return fmt.Errorf("permission denied: %q is a hard-blocked daemon secret path", path)
	}
	if isHardBlockedDaemonSecretPathLexical(path, nil) &&
		(s.IsHarnessAssistant() || s.isUnderExtraRoot(path) || s.isUnderReadOnlyExtra(path)) {
		return fmt.Errorf("permission denied: %q is a hard-blocked daemon secret path", path)
	}
	if isSensitiveDaemonPathLexical(path, nil) && !s.isUnderExtraRoot(path) && !s.isUnderReadOnlyExtra(path) {
		switch s.SensitiveDaemonReadPolicy() {
		case "deny":
			return fmt.Errorf("permission denied: reading protected daemon path %q is denied by host security settings", path)
		case "allow":
			// Extra sensitive-daemon read guard disabled by host setting;
			// fall through to explicit fs_read rules and workspace sandbox checks.
		default:
			if !s.hasActiveCallReadGrant(path, path) {
				return fmt.Errorf("permission denied: reading protected daemon path %q requires explicit one-time approval", path)
			}
		}
	}
	if s.isInteractive() {
		locked := s.Locked()
		rules := s.EffectiveRules()
		hasReadRules := false
		for _, r := range rules {
			if r.Kind == "fs_read" || r.Kind == "*" {
				hasReadRules = true
				break
			}
		}
		readEff := ""
		if hasReadRules {
			var r PermissionRule
			if readEff, r = MatchRules(rules, "fs_read", path, s.Root); readEff == "deny" {
				return fmt.Errorf("permission denied: read %q blocked by rule %q", path, r.Pattern)
			}
		}
		if locked {
			if prot, reason := IsProtectedWorkspacePath(s.Root, path, false); prot {
				inWs := s.Root != "" && isUnderWorkspacePath(s.Root, path)
				isProtInWs := inWs && prot
				allowedByRule := hasReadRules && readEff == "allow" && allowsPathByRule(rules, "fs_read", path, s.Root, isProtInWs)
				if !allowedByRule && readEff != "ask" {
					if weff, _ := MatchRules(rules, "fs_write", path, s.Root); weff == "allow" && allowsPathByRule(rules, "fs_write", path, s.Root, isProtInWs) {
						allowedByRule = true
					}
				}
				if !allowedByRule {
					return fmt.Errorf("Restricted to workspace: %s", reason)
				}
			}
		}
	}
	if s.Permissions == nil {
		return nil
	}
	if len(s.Permissions.FS.Read) == 0 {
		return fmt.Errorf("permission denied: this agent has no filesystem read permission")
	}
	return checkScopedPath("read", path, s.Permissions.FS.Read)
}

func (s *Sandbox) CheckWritePath(path string) error {
	path = normalizePlatformPath(path)
	if s != nil {
		target, tErr := canonicalOrParent(path)
		if isAdminIPCFilePath(path) || (tErr == nil && isAdminIPCFilePath(target)) {
			return fmt.Errorf("permission denied: %q is a hard-blocked daemon secret path and cannot be modified", path)
		}
		inReadOnlyAny := s.isUnderReadOnlyExtraRaw(path) || (tErr == nil && s.isUnderReadOnlyExtra(target))
		inExtraAny := s.isUnderExtraRootRaw(path) || (tErr == nil && s.isUnderExtraRoot(target))
		if (s.IsHarnessAssistant() || inExtraAny || inReadOnlyAny) &&
			(IsHardBlockedDaemonSecretPath(path) || (tErr == nil && IsHardBlockedDaemonSecretPath(target))) {
			return fmt.Errorf("permission denied: %q is a hard-blocked daemon secret path and cannot be modified", path)
		}
		if s.isUnderReadOnlyExtraRaw(path) || (tErr == nil && s.isUnderReadOnlyExtra(target)) {
			return fmt.Errorf("permission denied: %q is inside a read-only root and cannot be modified", path)
		}
		if s.isUnderScratchRaw(path) && (tErr != nil || !s.isUnderScratch(target)) {
			return fmt.Errorf("permission denied: path %q escapes scratch root", path)
		}
		inExtra := tErr == nil && s.isUnderExtraRoot(target) && s.isUnderExtraRootRaw(path)
		if !inExtra && (IsSensitiveDaemonPath(path) || (tErr == nil && IsSensitiveDaemonPath(target))) {
			return fmt.Errorf("permission denied: %q is a protected daemon path and cannot be modified", path)
		}
	}
	if s != nil && s.ProjectReadOnly() {
		if target, err := canonicalOrParent(path); err == nil && !s.isUnderExtraRoot(target) {
			return fmt.Errorf("permission denied: project workspace is read-only in this session")
		}
	}
	if s != nil && s.isInteractive() {
		target, err := canonicalOrParent(path)
		if err != nil {
			return fmt.Errorf("sandbox path: %w", err)
		}
		rules := s.EffectiveRules()
		if eff, r := MatchRules(rules, "fs_write", target, s.Root); eff == "deny" {
			return fmt.Errorf("permission denied: write %q blocked by rule %q", path, r.Pattern)
		} else {
			inWs := s.Root != "" && (isUnderWorkspacePath(s.Root, target) || isUnderWorkspacePath(s.Root, path))
			prot, protReason := IsProtectedWorkspacePath(s.Root, path, true)
			isProtInWs := inWs && prot
			allowedByRule := eff == "allow" && allowsPathByRule(rules, "fs_write", target, s.Root, isProtInWs)
			if !allowedByRule && s.Locked() {
				if prot {
					return fmt.Errorf("Restricted to workspace: %s", protReason)
				}
				rootAbs, rerr := canonical(s.Root)
				if rerr != nil {
					return fmt.Errorf("sandbox root: %w", rerr)
				}
				if !s.isAllowed(rootAbs, target) {
					return fmt.Errorf("Restricted to workspace: path %q is outside workspace root %q (switch to Full access to allow)", path, s.Root)
				}
			}
		}
	} else if err := s.CheckPath(path); err != nil {
		return err
	}
	if s == nil || s.Permissions == nil {
		return nil
	}
	if len(s.Permissions.FS.Write) == 0 {
		return fmt.Errorf("permission denied: this agent has no filesystem write permission")
	}
	return checkScopedPath("write", path, s.Permissions.FS.Write)
}

func checkScopedPath(op, path string, scopes []string) error {
	target, err := canonicalOrParent(path)
	if err != nil {
		return fmt.Errorf("permission path: %w", err)
	}
	for _, scope := range scopes {
		root, err := canonicalOrParent(scope)
		if err != nil {
			continue
		}
		if isUnder(root, target) {
			return nil
		}
	}
	return fmt.Errorf("permission denied: %s %q is outside declared scopes", op, path)
}

func (s *Sandbox) CheckExecScriptPermission() error {
	if s == nil || s.Permissions == nil {
		return nil
	}
	mode := strings.ToLower(strings.TrimSpace(s.Permissions.Bash.Mode))
	if mode == "" {
		mode = "none"
	}
	switch mode {
	case "none":
		return fmt.Errorf("permission denied: this agent has no bash permission")
	case "ask":
		return nil
	case "allowlist":
		for _, name := range s.Permissions.Bash.Allow {
			base := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(name))), ".exe")
			if base == "run_code" {
				return nil
			}
		}
		return fmt.Errorf("permission denied: bash command %q is not in allowlist", "run_code")
	default:
		return fmt.Errorf("permission denied: unsupported bash mode %q", mode)
	}
}

func (s *Sandbox) CheckBashPermission(cmd string) error {
	if s == nil || s.Permissions == nil {
		return nil
	}
	mode := strings.ToLower(strings.TrimSpace(s.Permissions.Bash.Mode))
	if mode == "" {
		mode = "none"
	}
	switch mode {
	case "none":
		return fmt.Errorf("permission denied: this agent has no bash permission")
	case "ask":
		// The local runtime obtains explicit consent for this capability at
		// every launch. Unlike durable consent, ask mode is never cached.
		return nil
	case "allowlist":
		allowed := map[string]bool{}
		for _, name := range s.Permissions.Bash.Allow {
			allowed[filepath.Base(strings.TrimSpace(name))] = true
		}
		if strings.ContainsAny(cmd, "`\n\r<>") || strings.Contains(cmd, "$(") {
			return fmt.Errorf("permission denied: bash allowlist does not permit substitution or redirection")
		}
		names := commandNames(cmd)
		if len(names) == 0 {
			return fmt.Errorf("permission denied: empty command")
		}
		for _, name := range names {
			if !allowed[name] {
				return fmt.Errorf("permission denied: bash command %q is not in allowlist", name)
			}
		}
		return nil
	default:
		return fmt.Errorf("permission denied: unsupported bash mode %q", mode)
	}
}

func commandNames(cmd string) []string {
	cmd = strings.NewReplacer("&&", ";", "||", ";", "|", ";").Replace(cmd)
	parts := strings.Split(cmd, ";")
	var out []string
	for _, part := range parts {
		name := firstCommandName(part)
		if name == "" || name == "cd" {
			continue
		}
		out = append(out, name)
	}
	return out
}

func firstCommandName(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return ""
	}
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return ""
	}
	name := fields[0]
	for strings.Contains(name, "=") && len(fields) > 1 {
		fields = fields[1:]
		name = fields[0]
	}
	return filepath.Base(strings.Trim(name, "'\""))
}
