package tools

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PermissionRule is a durable or session-scoped permission rule shared across
// config.json (`permission_rules`), SessionRecord (`sessionGrants`), and
// approval wire payloads (`proposedRule`).
type PermissionRule struct {
	ID        string `json:"id"`
	Effect    string `json:"effect"`  // "allow" | "ask" | "deny"
	Kind      string `json:"kind"`    // "exec" | "fs_read" | "fs_write" | "net" | "tool" | "mcp"
	Pattern   string `json:"pattern"` // normalized cmd prefix ("git push"), canonical path/glob ("/abs/dir/**", ".env.local"), host ("api.github.com", "*.npmjs.org"), tool name, or MCP pattern ("server/tool", "server/*", "*")
	Label     string `json:"label,omitempty"`
	CreatedAt int64  `json:"createdAt,omitempty"`
}

// GuardKind values identify high-risk security guards whose behavior is
// governed by dedicated host settings (SensitiveDaemonReadPolicy and
// ShellPipeToInterpreterPolicy).
const (
	GuardKindSensitiveDaemonRead    = "sensitive_daemon_read"
	GuardKindShellPipeToInterpreter = "shell_pipe_to_interpreter"
)

// NormalizeGuardPolicy canonicalizes a high-risk guard policy ("ask" | "allow" | "deny").
// Empty or unknown values safely default to "ask".
func NormalizeGuardPolicy(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "allow":
		return "allow"
	case "deny":
		return "deny"
	default:
		return "ask"
	}
}

// ToolApprovalMeta carries structured capability, risk, and scoped rule
// metadata on tool_approval_request and session_data.pendingApproval.
type ToolApprovalMeta struct {
	Capability      string          `json:"capability,omitempty"` // "exec" | "fs_read" | "fs_write" | "net" | "tool" | "mcp"
	Target          string          `json:"target,omitempty"`
	Reason          string          `json:"reason,omitempty"`
	Risk            string          `json:"risk,omitempty"`       // "low" | "medium" | "high"
	AccessMode      string          `json:"accessMode,omitempty"` // "ask" | "auto" | "full"
	GuardKind       string          `json:"guardKind,omitempty"`  // "" | "sensitive_daemon_read" | "shell_pipe_to_interpreter"
	ProposedRule    *PermissionRule `json:"proposedRule,omitempty"`
	AlternateRule   *PermissionRule `json:"alternateRule,omitempty"`
	CanAllowSession bool            `json:"canAllowSession"`
	CanAllowAlways  bool            `json:"canAllowAlways"`
	// CallGrants holds ephemeral one-shot rules applied ONLY to this single tool
	// invocation if the user approves ("once", "session", or "always") so mid-execution
	// runner hooks do not double-prompt for the exact target approved pre-tool.
	CallGrants []PermissionRule `json:"-"`
	// Internal dual-guard flags (never serialized to client WS wire JSON) so a
	// command triggering both guards never auto-approves when only one is relaxed.
	SensitiveDaemonGuard bool `json:"-"`
	ShellPipeGuard       bool `json:"-"`
}

// PolicyVerdict represents the decision from the 3-tier policy evaluator.
type PolicyVerdict string

const (
	VerdictAllow PolicyVerdict = "allow"
	VerdictAsk   PolicyVerdict = "ask"
	VerdictDeny  PolicyVerdict = "deny"
)

// PolicyEvaluation is the result of evaluating a tool call or mid-execution
// capability request against rules and the session access mode.
type PolicyEvaluation struct {
	Verdict         PolicyVerdict
	Meta            ToolApprovalMeta
	sensitiveDaemon bool
	pipeCodeSink    bool
	explicitRuleAsk bool
}

// AllowsPathByRule reports whether an explicit allow rule authorizes capKind
// ("fs_read" | "fs_write") on targetPath inside workspace while respecting
// protected workspace path safeguards (broad `<ws>/**` rules never auto-allow
// `.env`, `.git/hooks`, `.git/config`, `.indirect`, etc.).
func AllowsPathByRule(rules []PermissionRule, capKind, targetPath, workspace string) bool {
	if len(rules) == 0 || strings.TrimSpace(targetPath) == "" {
		return false
	}
	normTarget := normalizePlatformPath(targetPath)
	normWs := normalizePlatformPath(workspace)
	canonTarget := normTarget
	if c, err := canonicalOrParent(normTarget); err == nil && c != "" {
		canonTarget = c
	}
	inWs := normWs != "" && (isUnderWorkspacePath(normWs, canonTarget) || isUnderWorkspacePath(normWs, normTarget))
	forWrite := capKind == "fs_write"
	prot, _ := IsProtectedWorkspacePath(normWs, canonTarget, forWrite)
	if !prot && canonTarget != normTarget {
		prot, _ = IsProtectedWorkspacePath(normWs, normTarget, forWrite)
	}
	return allowsPathByRule(rules, capKind, canonTarget, normWs, inWs && prot)
}

// NewRuleID generates a compact unique identifier for a PermissionRule.
func NewRuleID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("rule_%d", time.Now().UnixNano())
	}
	return "rule_" + hex.EncodeToString(b[:])
}

// ValidateAndNormalizeRule validates and normalizes one PermissionRule.
func ValidateAndNormalizeRule(r PermissionRule) (PermissionRule, error) {
	r.Effect = strings.ToLower(strings.TrimSpace(r.Effect))
	switch r.Effect {
	case "allow", "ask", "deny":
	default:
		return PermissionRule{}, fmt.Errorf("invalid permission rule effect %q (must be allow, ask, or deny)", r.Effect)
	}
	r.Kind = strings.ToLower(strings.TrimSpace(r.Kind))
	switch r.Kind {
	case "exec", "fs_read", "fs_write", "net", "tool", "mcp":
	default:
		return PermissionRule{}, fmt.Errorf("invalid permission rule kind %q", r.Kind)
	}
	pat := strings.TrimSpace(r.Pattern)
	if pat == "" {
		return PermissionRule{}, fmt.Errorf("permission rule pattern cannot be empty")
	}
	switch r.Kind {
	case "exec":
		pat = normalizeExecString(pat)
	case "fs_read", "fs_write":
		pat = normalizeRulePathPattern(pat)
	case "net":
		pat = strings.ToLower(pat)
	case "tool":
		pat = strings.ToLower(pat)
	case "mcp":
		normMCP, err := NormalizeMCPPattern(pat)
		if err != nil {
			return PermissionRule{}, err
		}
		pat = normMCP
	}
	if pat == "" {
		return PermissionRule{}, fmt.Errorf("permission rule pattern cannot be empty")
	}
	r.Pattern = pat
	r.ID = strings.TrimSpace(r.ID)
	if r.ID == "" {
		r.ID = NewRuleID()
	}
	r.Label = strings.TrimSpace(r.Label)
	return r, nil
}

// NormalizeMCPPattern normalizes MCP permission patterns:
//   - "mcp(server/tool)" -> "server/tool"
//   - "mcp(server/*)"    -> "server/*"
//   - "mcp(*)"           -> "*"
//   - "server/$list_resources", "server/$read_resource" -> preserved as-is
func NormalizeMCPPattern(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if len(s) >= 5 && strings.EqualFold(s[:4], "mcp(") && strings.HasSuffix(s, ")") {
		s = strings.TrimSpace(s[4 : len(s)-1])
	}
	if s == "" {
		return "", fmt.Errorf("mcp permission pattern cannot be empty")
	}
	if strings.ContainsAny(s, " \t\r\n\x00") {
		return "", fmt.Errorf("mcp permission pattern %q cannot contain whitespace or control characters", raw)
	}
	if s == "*" {
		return "*", nil
	}
	server, tool, ok := strings.Cut(s, "/")
	if !ok || server == "" || tool == "" {
		return "", fmt.Errorf("invalid mcp permission pattern %q (expected server/tool, server/*, or *)", raw)
	}
	if server == "*" {
		if tool == "*" {
			return "*", nil
		}
		return "", fmt.Errorf("invalid mcp permission pattern %q (wildcard server must be * or */*)", raw)
	}
	return server + "/" + tool, nil
}

// NormalizePermissionRules returns a validated, deduplicated slice of rules,
// dropping malformed entries defensively when loading from disk.
func NormalizePermissionRules(in []PermissionRule) []PermissionRule {
	if len(in) == 0 {
		return nil
	}
	out := make([]PermissionRule, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, r := range in {
		norm, err := ValidateAndNormalizeRule(r)
		if err != nil {
			continue
		}
		key := norm.Effect + "|" + norm.Kind + "|" + ruleDedupPattern(norm.Kind, norm.Pattern)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, norm)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// UpsertPermissionRule appends r to existing if an equivalent (Effect, Kind, Pattern)
// rule is not already present, returning a new slice.
func UpsertPermissionRule(existing []PermissionRule, r PermissionRule) ([]PermissionRule, bool) {
	norm, err := ValidateAndNormalizeRule(r)
	if err != nil {
		return append([]PermissionRule(nil), existing...), false
	}
	if norm.CreatedAt == 0 {
		norm.CreatedAt = time.Now().UnixMilli()
	}
	targetKey := norm.Effect + "|" + norm.Kind + "|" + ruleDedupPattern(norm.Kind, norm.Pattern)
	out := make([]PermissionRule, 0, len(existing)+1)
	for _, cur := range existing {
		cn, cerr := ValidateAndNormalizeRule(cur)
		if cerr != nil {
			continue
		}
		k := cn.Effect + "|" + cn.Kind + "|" + ruleDedupPattern(cn.Kind, cn.Pattern)
		if k == targetKey {
			return append([]PermissionRule(nil), existing...), false
		}
		out = append(out, cn)
	}
	out = append(out, norm)
	return out, true
}

func ruleDedupPattern(kind, pat string) string {
	if runtime.GOOS == "windows" && (kind == "fs_read" || kind == "fs_write") {
		return strings.ToLower(pat)
	}
	return pat
}

func normalizeExecString(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func normalizeRulePathPattern(p string) string {
	p = normalizePlatformPath(strings.TrimSpace(p))
	if p == "" {
		return ""
	}
	slashed := strings.ReplaceAll(p, `\`, `/`)
	if strings.HasSuffix(slashed, "/**") {
		base := strings.TrimSuffix(slashed, "/**")
		if base == "" || base == "/" {
			return "/**"
		}
		if filepath.IsAbs(p) {
			if c, err := canonicalOrParent(filepath.FromSlash(base)); err == nil {
				base = filepath.ToSlash(c)
			}
		}
		return strings.TrimRight(base, "/") + "/**"
	}
	if strings.HasSuffix(slashed, "/*") {
		base := strings.TrimSuffix(slashed, "/*")
		if filepath.IsAbs(p) {
			if c, err := canonicalOrParent(filepath.FromSlash(base)); err == nil {
				base = filepath.ToSlash(c)
			}
		}
		return strings.TrimRight(base, "/") + "/*"
	}
	if filepath.IsAbs(p) && !strings.ContainsAny(slashed, "*?[") {
		if c, err := canonicalOrParent(filepath.FromSlash(slashed)); err == nil {
			return filepath.ToSlash(c)
		}
	}
	return path.Clean(slashed)
}

// MatchRules evaluates explicit rules with strict Deny > Ask > Allow precedence.
// Returns ("deny", rule), ("ask", rule), ("allow", rule), or ("", zero).
func MatchRules(rules []PermissionRule, kind, target, workspace string) (string, PermissionRule) {
	var matchedAsk *PermissionRule
	var matchedAllow *PermissionRule
	for i := range rules {
		r := rules[i]
		if !strings.EqualFold(r.Kind, kind) {
			continue
		}
		if !matchSingleRule(r, target, workspace) {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(r.Effect)) {
		case "deny":
			return "deny", r
		case "ask":
			if matchedAsk == nil {
				cp := r
				matchedAsk = &cp
			}
		case "allow":
			if matchedAllow == nil {
				cp := r
				matchedAllow = &cp
			}
		}
	}
	if matchedAsk != nil {
		return "ask", *matchedAsk
	}
	if matchedAllow != nil {
		return "allow", *matchedAllow
	}
	return "", PermissionRule{}
}

func isPolicyReadOnlyPTC(rawArgs json.RawMessage) bool {
	var a ExecScriptArgs
	if err := unmarshalToolArgsNoRequired("run_code", rawArgs, &a); err != nil {
		return false
	}
	if strings.TrimSpace(a.Code) == "" || a.Background || a.Stdin != "" || len(a.Env) > 0 {
		return false
	}
	if codeUsesOSOrNodeGlobals(a.Code) {
		return false
	}
	return a.ReadOnly || codeReferencesPTCTools(a.Code)
}

func matchSingleRule(r PermissionRule, target, workspace string) bool {
	pat := strings.TrimSpace(r.Pattern)
	target = strings.TrimSpace(target)
	if pat == "" || target == "" {
		return false
	}
	switch strings.ToLower(r.Kind) {
	case "tool":
		return pat == "*" || strings.EqualFold(pat, target)
	case "mcp":
		return matchMCPPattern(pat, target)
	case "exec":
		normPat := normalizeExecString(pat)
		normTarget := normalizeExecString(target)
		if normPat == "*" {
			return true
		}
		if normTarget == normPat {
			return true
		}
		if strings.HasPrefix(normTarget, normPat+" ") {
			// Do not let a prefix rule match shell chaining if raw shell string was passed.
			rest := normTarget[len(normPat):]
			if !strings.ContainsAny(rest, ";&|`\n") {
				return true
			}
		}
		return false
	case "net":
		return matchNetPattern(pat, target)
	case "fs_read", "fs_write":
		return matchPathPattern(pat, target, workspace)
	default:
		return false
	}
}

func matchMCPPattern(pat, target string) bool {
	normPat, err := NormalizeMCPPattern(pat)
	if err != nil {
		return false
	}
	normTarget, err := NormalizeMCPPattern(target)
	if err != nil {
		return false
	}
	if normPat == "*" {
		return true
	}
	if normPat == normTarget {
		return true
	}
	if strings.HasSuffix(normPat, "/*") {
		prefix := strings.TrimSuffix(normPat, "/*")
		tSrv, tTool, ok := strings.Cut(normTarget, "/")
		return ok && tSrv == prefix && tTool != ""
	}
	return false
}

func matchNetPattern(pat, target string) bool {
	p := strings.ToLower(strings.TrimSpace(pat))
	t := strings.ToLower(strings.TrimSpace(target))
	if p == "" || t == "" {
		return false
	}
	if p == "*" || p == t {
		return true
	}
	tHost, tPort := splitHostPortLoose(t)
	pHost, pPort := splitHostPortLoose(p)
	if pPort != "" && tPort != "" && pPort != tPort {
		return false
	}
	if pPort != "" && tPort == "" {
		return false
	}
	if pHost == "*" || pHost == tHost {
		return true
	}
	if strings.HasPrefix(pHost, "*.") {
		suffix := pHost[1:] // ".example.com"
		if strings.HasSuffix(tHost, suffix) && len(tHost) > len(suffix) {
			return true
		}
	}
	return false
}

func splitHostPortLoose(s string) (string, string) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			s = u.Host
		}
	}
	if h, p, err := net.SplitHostPort(s); err == nil {
		return strings.Trim(h, "[]"), p
	}
	return strings.Trim(s, "[]"), ""
}

func urlEffectivePort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if p := strings.TrimSpace(u.Port()); p != "" {
		return p
	}
	switch strings.ToLower(strings.TrimSpace(u.Scheme)) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

// matchNetRulesHostPort evaluates "net" rules against both host:port (when port
// is non-empty) and bare host, preserving strict Deny > Ask > Allow precedence across
// both forms so port-scoped rules (e.g. "127.0.0.1:8080") and host-only rules
// (e.g. "example.com") both work consistently.
func matchNetRulesHostPort(rules []PermissionRule, host, port, workspace string) (string, PermissionRule) {
	h := strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	p := strings.TrimSpace(port)
	var candidates []string
	if h != "" && p != "" {
		candidates = append(candidates, net.JoinHostPort(h, p))
	}
	if h != "" {
		candidates = append(candidates, h)
	}
	var matchedAsk *PermissionRule
	var matchedAllow *PermissionRule
	for _, target := range candidates {
		eff, r := MatchRules(rules, "net", target, workspace)
		switch eff {
		case "deny":
			return "deny", r
		case "ask":
			if matchedAsk == nil {
				cp := r
				matchedAsk = &cp
			}
		case "allow":
			if matchedAllow == nil {
				cp := r
				matchedAllow = &cp
			}
		}
	}
	if matchedAsk != nil {
		return "ask", *matchedAsk
	}
	if matchedAllow != nil {
		return "allow", *matchedAllow
	}
	return "", PermissionRule{}
}

func matchPathPattern(pat, target, workspace string) bool {
	normPat := normalizeRulePathPattern(pat)
	if normPat == "" {
		return false
	}
	resolved := normalizePlatformPath(target)
	workspace = normalizePlatformPath(workspace)
	if !filepath.IsAbs(resolved) && workspace != "" {
		resolved = filepath.Join(workspace, resolved)
	}
	if c, err := canonicalOrParent(resolved); err == nil {
		resolved = c
	}
	targetSlash := filepath.ToSlash(filepath.Clean(resolved))
	cmpPat := normPat
	cmpTarget := targetSlash
	if runtime.GOOS == "windows" {
		cmpPat = strings.ToLower(cmpPat)
		cmpTarget = strings.ToLower(cmpTarget)
	}
	if cmpPat == "/**" || cmpPat == "*" {
		return true
	}
	// Relative basename/subpath pattern (e.g. ".env.local", "*.pem")
	if !strings.HasPrefix(normPat, "/") && (len(normPat) < 2 || normPat[1] != ':') {
		base := path.Base(cmpTarget)
		if ok, _ := path.Match(cmpPat, base); ok {
			return true
		}
		if workspace != "" {
			wsCanon := workspace
			if c, err := canonicalOrParent(workspace); err == nil {
				wsCanon = c
			}
			wsSlash := filepath.ToSlash(filepath.Clean(wsCanon))
			if runtime.GOOS == "windows" {
				wsSlash = strings.ToLower(wsSlash)
			}
			if strings.HasPrefix(cmpTarget, wsSlash+"/") {
				rel := strings.TrimPrefix(cmpTarget, wsSlash+"/")
				if rel == cmpPat {
					return true
				}
				if strings.HasSuffix(cmpPat, "/**") {
					prefix := strings.TrimSuffix(cmpPat, "/**")
					if rel == prefix || strings.HasPrefix(rel, prefix+"/") {
						return true
					}
				}
				if ok, _ := path.Match(cmpPat, rel); ok {
					return true
				}
			}
		}
		return false
	}
	if strings.HasSuffix(cmpPat, "/**") {
		base := strings.TrimSuffix(cmpPat, "/**")
		return cmpTarget == base || strings.HasPrefix(cmpTarget, base+"/")
	}
	if strings.HasSuffix(cmpPat, "/*") {
		base := strings.TrimSuffix(cmpPat, "/*")
		if !strings.HasPrefix(cmpTarget, base+"/") {
			return false
		}
		rem := strings.TrimPrefix(cmpTarget, base+"/")
		return !strings.Contains(rem, "/")
	}
	if cmpTarget == cmpPat {
		return true
	}
	if ok, _ := path.Match(cmpPat, cmpTarget); ok {
		return true
	}
	return false
}

// IsSafeEnvTemplateName reports whether base is a committed template file like
// .env.example that may be read without prompting in auto mode.
func IsSafeEnvTemplateName(base string) bool {
	switch strings.ToLower(base) {
	case ".env.example", ".env.sample", ".env.template", ".env.dist", ".env.defaults", ".env.schema":
		return true
	default:
		return false
	}
}

// IsProtectedWorkspacePath checks whether target (an absolute or workspace-relative
// path) hits a protected subpath inside workspace (.git/hooks/**, .git/config,
// .indirect/**, .env*, private keys, .npmrc, .netrc).
func IsProtectedWorkspacePath(workspace, target string, forWrite bool) (bool, string) {
	if target == "" {
		return false, ""
	}
	resolved := normalizePlatformPath(target)
	workspace = normalizePlatformPath(workspace)
	if !filepath.IsAbs(resolved) && workspace != "" {
		resolved = resolvePathForPolicy(workspace, resolved)
	}
	canon, err := canonicalizeForPolicy(resolved)
	if err != nil {
		canon = filepath.Clean(resolved)
	}
	slashPath := filepath.ToSlash(canon)
	if prot, reason := checkProtectedSlashPath(slashPath, forWrite); prot {
		return true, reason
	}

	// Also inspect unresolved lexical path so a symlink inside .git/hooks, .indirect,
	// or named .env pointing elsewhere does not bypass detection.
	lexSlash := filepath.ToSlash(filepath.Clean(resolved))
	if !strings.EqualFold(lexSlash, slashPath) {
		if prot, reason := checkProtectedSlashPath(lexSlash, forWrite); prot {
			return true, reason
		}
	}
	return false, ""
}

// normalizeWindowsSecretBase strips Windows NTFS Alternate Data Stream
// suffixes (`:stream`, `::$DATA`) and Win32 trailing dots/ASCII spaces
// (`config.json.`, `secrets.json `) from a single path segment.
func normalizeWindowsSecretBase(seg string) string {
	if seg == "" || seg == "." || seg == ".." {
		return seg
	}
	if len(seg) == 2 && isASCIIAlpha(seg[0]) && seg[1] == ':' {
		return seg
	}
	if idx := strings.IndexByte(seg, ':'); idx >= 0 {
		seg = seg[:idx]
	}
	return strings.TrimRight(seg, ". ")
}

// hasWindowsADS reports whether p contains an NTFS Alternate Data Stream
// separator (`:`) anywhere after an optional drive-letter or `\\?\` prefix.
func hasWindowsADS(p string) bool {
	s := strings.TrimSpace(p)
	if s == "" || strings.Contains(s, "://") {
		return false
	}
	if preLen := windowsVerbatimPrefixLen(s); preLen > 0 {
		s = s[preLen:]
	} else if len(s) >= 2 && isASCIIAlpha(s[0]) && s[1] == ':' {
		s = s[2:]
	}
	return strings.IndexByte(s, ':') >= 0
}

// normalizeSecretSlashPath normalizes separators, strips any `\\?\` verbatim
// prefix, and applies normalizeWindowsSecretBase to every non-drive segment so
// NTFS ADS (`config.json::$DATA`) and trailing dot/space (`secrets.json. `)
// bypasses are caught consistently on both Windows and POSIX tests.
func normalizeSecretSlashPath(p string) (normSlash string, normLower string, normBase string) {
	p = normalizePlatformPath(p)
	if strings.HasPrefix(p, `\\?\`) {
		if len(p) >= 8 && strings.EqualFold(p[4:8], `UNC\`) {
			p = `\\` + p[8:]
		} else {
			p = p[4:]
		}
	}
	slashed := strings.ReplaceAll(p, `\`, `/`)
	cleaned := path.Clean(slashed)
	if cleaned == "." {
		return ".", ".", "."
	}
	hasLeadingSlash := strings.HasPrefix(cleaned, "/")
	parts := strings.Split(cleaned, "/")
	out := make([]string, 0, len(parts))
	for i, seg := range parts {
		if seg == "" {
			continue
		}
		if i == 0 && len(seg) == 2 && isASCIIAlpha(seg[0]) && seg[1] == ':' {
			out = append(out, seg)
			continue
		}
		norm := normalizeWindowsSecretBase(seg)
		if norm == "" {
			norm = seg
		}
		out = append(out, norm)
	}
	if hasLeadingSlash {
		normSlash = "/" + strings.Join(out, "/")
	} else {
		normSlash = strings.Join(out, "/")
	}
	if normSlash == "" {
		normSlash = cleaned
	}
	normLower = strings.ToLower(normSlash)
	normBase = path.Base(normLower)
	return normSlash, normLower, normBase
}

func checkProtectedSlashPath(slashPath string, forWrite bool) (bool, string) {
	_, lowerSlash, base := normalizeSecretSlashPath(slashPath)
	ads := hasWindowsADS(slashPath)
	if (runtime.GOOS == "windows" && ads) || strings.Contains(strings.ToLower(slashPath), "::$data") {
		return true, fmt.Sprintf("Accessing Windows alternate data stream path %q requires approval", path.Base(slashPath))
	}

	// Check .git/hooks and .git/config anywhere in path components.
	if strings.Contains(lowerSlash, "/.git/hooks/") || strings.HasSuffix(lowerSlash, "/.git/hooks") {
		return true, "Git repository hooks (.git/hooks) can execute arbitrary commands on git operations"
	}
	if strings.HasSuffix(lowerSlash, "/.git/config") {
		return true, "Git repository configuration (.git/config) controls remotes, credentials, and hooks"
	}
	if forWrite && strings.HasSuffix(lowerSlash, "/.git") {
		return true, "Modifying .git metadata directly requires explicit approval"
	}
	if strings.Contains(lowerSlash, "/.indirect/") || strings.HasSuffix(lowerSlash, "/.indirect") {
		if forWrite {
			return true, "Modifying .indirect configuration requires approval"
		}
		return true, "Reading .indirect configuration requires approval"
	}
	if forWrite && (strings.HasSuffix(lowerSlash, "/.vscode/tasks.json") || strings.HasSuffix(lowerSlash, "/.vscode/launch.json") || strings.HasSuffix(lowerSlash, "/.vscode/settings.json")) {
		return true, "Modifying IDE workspace execution settings (.vscode) requires approval"
	}

	if base == ".env" || strings.HasPrefix(base, ".env.") {
		if !forWrite && !ads && IsSafeEnvTemplateName(base) {
			return false, ""
		}
		if forWrite {
			return true, fmt.Sprintf("Modifying environment file %q requires approval", path.Base(slashPath))
		}
		return true, fmt.Sprintf("Reading environment secret file %q requires approval", path.Base(slashPath))
	}

	switch base {
	case ".npmrc", ".netrc", ".pypirc", "id_rsa", "id_ed25519", "id_ecdsa", "id_dsa",
		"mcp_secrets.json", "mcp_oauth_tokens.json":
		return true, fmt.Sprintf("Accessing credential/key file %q requires approval", path.Base(slashPath))
	}
	if strings.Contains(lowerSlash, "/mcp_pids/") || strings.HasSuffix(lowerSlash, "/mcp_pids") {
		return true, "Accessing daemon MCP process state (mcp_pids) requires approval"
	}
	for _, ext := range []string{".pem", ".key", ".p12", ".pfx"} {
		if strings.HasSuffix(base, ext) {
			return true, fmt.Sprintf("Accessing key/certificate file %q requires approval", path.Base(slashPath))
		}
	}
	return false, ""
}

// isBroadWorkspaceCoverPattern reports whether rulePattern is a broad root/workspace
// directory glob (such as "*" or "<workspace>/**") rather than an explicit rule for
// a protected file or subpath inside workspace.
func isBroadWorkspaceCoverPattern(rulePattern, workspace string) bool {
	pat := strings.TrimSpace(rulePattern)
	if pat == "" || pat == "*" || pat == "**" || pat == "/**" {
		return true
	}
	if workspace == "" || !strings.HasSuffix(pat, "/**") {
		return false
	}
	wsCanon, err := canonicalOrParent(workspace)
	if err != nil {
		wsCanon = filepath.Clean(workspace)
	}
	prefix := strings.TrimSuffix(pat, "/**")
	if prefix == "" {
		return true
	}
	pOS := filepath.FromSlash(normalizePlatformPath(prefix))
	if !filepath.IsAbs(pOS) {
		pOS = filepath.Join(wsCanon, pOS)
	}
	pCanon, err := canonicalOrParent(pOS)
	if err != nil {
		pCanon = filepath.Clean(pOS)
	}
	// If wsCanon is equal to or under pCanon, then pat ("<pCanon>/**") covers the
	// entire workspace root and must not implicitly unlock protected subpaths.
	return isUnder(pCanon, wsCanon)
}

func allowsPathByRule(rules []PermissionRule, capKind, targetPath, workspace string, isProtectedInWs bool) bool {
	if eff, _ := MatchRules(rules, capKind, targetPath, workspace); eff != "allow" {
		return false
	}
	for _, r := range rules {
		if strings.ToLower(strings.TrimSpace(r.Effect)) != "allow" {
			continue
		}
		if strings.ToLower(strings.TrimSpace(r.Kind)) != capKind {
			continue
		}
		if !matchPathPattern(r.Pattern, targetPath, workspace) {
			continue
		}
		if isProtectedInWs && isBroadWorkspaceCoverPattern(r.Pattern, workspace) {
			continue
		}
		return true
	}
	return false
}

var (
	protectedDaemonRootsMu sync.RWMutex
	protectedDaemonRoots   []string
)

// RegisterProtectedDaemonRoot registers the daemon's data root (<daemonRoot>)
// so ProposePathRule never offers persistent allow rules over internal daemon
// config, secret stores, OAuth tokens, PID files, or runner state.
func RegisterProtectedDaemonRoot(root string) {
	clean := normalizePlatformPath(strings.TrimSpace(root))
	if clean == "" {
		return
	}
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	canon, err := canonicalOrParent(clean)
	if err != nil {
		canon = filepath.Clean(clean)
	}
	protectedDaemonRootsMu.Lock()
	defer protectedDaemonRootsMu.Unlock()
	for _, cur := range protectedDaemonRoots {
		if samePathPlatform(cur, canon) {
			return
		}
	}
	protectedDaemonRoots = append(protectedDaemonRoots, canon)
	if !samePathPlatform(clean, canon) {
		protectedDaemonRoots = append(protectedDaemonRoots, filepath.Clean(clean))
	}
}

// ProtectedDaemonRoots returns a defensive copy of all registered daemon data
// roots so RuntimeJailSpec can propagate them across child --sh/--js processes.
func ProtectedDaemonRoots() []string {
	protectedDaemonRootsMu.RLock()
	defer protectedDaemonRootsMu.RUnlock()
	if len(protectedDaemonRoots) == 0 {
		return nil
	}
	return append([]string(nil), protectedDaemonRoots...)
}

// IsHardBlockedDaemonSecretPath reports whether targetPath touches an
// ALWAYS-forbidden daemon credential, key, vault, IPC token, or slot config
// path (checked on both the raw lexical path and the canonical symlink-resolved
// target). Even harness_assistant sessions with ExtraRoots inside <daemonRoot>
// and/or "full" access mode are unconditionally denied access to these paths.
func IsHardBlockedDaemonSecretPath(targetPath string) bool {
	return IsHardBlockedDaemonSecretPathWithRoots(targetPath, nil)
}

// IsHardBlockedDaemonSecretPathWithRoots is IsHardBlockedDaemonSecretPath plus
// optional extra daemon roots (propagated via RuntimeJailSpec in child processes).
func IsHardBlockedDaemonSecretPathWithRoots(targetPath string, extraDaemonRoots []string) bool {
	if strings.TrimSpace(targetPath) == "" {
		return false
	}
	normTarget := normalizePlatformPath(targetPath)
	if isHardBlockedDaemonSecretPathLexical(normTarget, extraDaemonRoots) {
		return true
	}
	if normTarget != targetPath && isHardBlockedDaemonSecretPathLexical(targetPath, extraDaemonRoots) {
		return true
	}
	if canon, err := canonicalizeForPolicy(normTarget); err == nil && canon != "" {
		if isHardBlockedDaemonSecretPathLexical(canon, extraDaemonRoots) {
			return true
		}
	}
	return false
}

func isUnderDaemonRootLexical(rawP, normSlash, normLower string, extraDaemonRoots []string) bool {
	if strings.Contains(normLower, "/.indirect-code/") || strings.HasSuffix(normLower, "/.indirect-code") || strings.Contains(normLower, "/slots/") {
		return true
	}
	normOS := filepath.FromSlash(normSlash)
	protectedDaemonRootsMu.RLock()
	roots := append([]string(nil), protectedDaemonRoots...)
	protectedDaemonRootsMu.RUnlock()
	for _, r := range roots {
		if isUnder(r, rawP) || isUnder(r, normOS) {
			return true
		}
	}
	for _, r := range extraDaemonRoots {
		if strings.TrimSpace(r) != "" && (isUnder(r, rawP) || isUnder(r, normOS)) {
			return true
		}
	}
	return false
}

func isHardBlockedDaemonSecretPathLexical(p string, extraDaemonRoots []string) bool {
	p = normalizePlatformPath(p)
	normSlash, lower, base := normalizeSecretSlashPath(p)
	switch base {
	case "secrets.json", "secrets.enc", "secrets_transport.key",
		"mcp_secrets.json", "mcp_oauth_tokens.json", "admin-ipc.json":
		return true
	}
	for _, ext := range []string{".key", ".pem", ".p12", ".pfx"} {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	if strings.Contains(lower, "/mcp_pids/") || strings.HasSuffix(lower, "/mcp_pids") {
		return true
	}
	if base == "config.json" {
		// Allow app-local config.json files inside <slot>/apps/<appId>/frontend|backend|data
		// (sibling apps remain blocked by IsSensitiveDaemonPath; daemon/slot config.json stays hard-blocked).
		if isUnderDaemonRootLexical(p, normSlash, lower, extraDaemonRoots) && !strings.Contains(lower, "/apps/") {
			return true
		}
	}
	if hasWindowsADS(p) {
		if strings.Contains(strings.ToLower(p), "::$data") || isUnderDaemonRootLexical(p, normSlash, lower, extraDaemonRoots) {
			return true
		}
	}
	return false
}

// isAdminIPCFilePath reports whether targetPath (raw or symlink-resolved)
// points to the local daemon admin IPC descriptor (admin-ipc.json), which
// carries the daemon's admin bearer token and is ALWAYS denied in every session.
func isAdminIPCFilePath(targetPath string) bool {
	if strings.TrimSpace(targetPath) == "" {
		return false
	}
	check := func(p string) bool {
		_, _, base := normalizeSecretSlashPath(p)
		return base == "admin-ipc.json"
	}
	if check(targetPath) {
		return true
	}
	if canon, err := canonicalizeForPolicy(normalizePlatformPath(targetPath)); err == nil && canon != "" {
		return check(canon)
	}
	return false
}

// IsSensitiveDaemonPath reports whether targetPath touches daemon-internal
// state or credentials (<daemonRoot>, mcp_secrets.json, mcp_oauth_tokens.json,
// mcp_pids, runners, or slot config files) over which writes are always denied
// and persistent read allow rules must never be offered or honored.
func IsSensitiveDaemonPath(targetPath string) bool {
	return IsSensitiveDaemonPathWithRoots(targetPath, nil)
}

// IsSensitiveDaemonPathWithRoots is IsSensitiveDaemonPath plus optional extra
// daemon roots (e.g. propagated through RuntimeJailSpec in child processes).
func IsSensitiveDaemonPathWithRoots(targetPath string, extraRoots []string) bool {
	if strings.TrimSpace(targetPath) == "" {
		return false
	}
	normTarget := normalizePlatformPath(targetPath)
	if isSensitiveDaemonPathLexical(normTarget, extraRoots) {
		return true
	}
	if normTarget != targetPath && isSensitiveDaemonPathLexical(targetPath, extraRoots) {
		return true
	}
	if canon, err := canonicalizeForPolicy(normTarget); err == nil && canon != "" {
		if isSensitiveDaemonPathLexical(canon, extraRoots) {
			return true
		}
	}
	return false
}

// isSensitiveDaemonPathLexical checks targetPath without hitting the filesystem
// (used directly by IsSensitiveDaemonPathWithRoots and fast-path directory walks
// on already-canonicalized non-symlink entries).
func isSensitiveDaemonPathLexical(p string, extraRoots []string) bool {
	p = normalizePlatformPath(p)
	normSlash, lower, base := normalizeSecretSlashPath(p)
	switch base {
	case "mcp_secrets.json", "mcp_oauth_tokens.json", "secrets_transport.key", "admin-ipc.json", "secrets.enc":
		return true
	case "config.json", "projects.json", "secrets.json":
		if strings.Contains(lower, "/slots/") || strings.Contains(lower, "/.indirect-code/") {
			return true
		}
	}
	for _, marker := range []string{"/.indirect-code/", "/mcp_pids/"} {
		if strings.Contains(lower, marker) || strings.HasSuffix(lower, strings.TrimSuffix(marker, "/")) {
			return true
		}
	}
	normOS := filepath.FromSlash(normSlash)
	protectedDaemonRootsMu.RLock()
	roots := append([]string(nil), protectedDaemonRoots...)
	protectedDaemonRootsMu.RUnlock()
	for _, r := range roots {
		if isUnder(r, p) || isUnder(r, normOS) {
			return true
		}
	}
	for _, r := range extraRoots {
		if strings.TrimSpace(r) != "" && (isUnder(r, p) || isUnder(r, normOS)) {
			return true
		}
	}
	return false
}

// ProposePathRule builds a safe PermissionRule for a filesystem read or write
// approval prompt, avoiding overly broad home/root/temp globs and never offering
// persistent rules for sensitive SSH/cloud/PGP keystores or daemon internal files.
func ProposePathRule(kind, targetPath, workspace string, isProtected bool) (*PermissionRule, bool) {
	if targetPath == "" {
		return nil, false
	}
	targetPath = normalizePlatformPath(targetPath)
	workspace = normalizePlatformPath(workspace)
	canon, err := canonicalOrParent(targetPath)
	if err != nil {
		canon = filepath.Clean(targetPath)
	}
	if IsSensitiveDaemonPath(targetPath) || IsSensitiveDaemonPath(canon) {
		return nil, false
	}
	slash := filepath.ToSlash(canon)
	lower := strings.ToLower(slash)
	for _, sensitive := range []string{"/.ssh/", "/.gnupg/", "/.aws/credentials", "/.kube/config"} {
		if strings.Contains(lower, sensitive) {
			return nil, false
		}
	}
	base := path.Base(lower)
	if base == "id_rsa" || base == "id_ed25519" || base == "id_ecdsa" || strings.HasSuffix(base, ".key") || strings.HasSuffix(base, ".pem") {
		if !isUnderWorkspacePath(workspace, canon) {
			return nil, false
		}
	}
	// Protected files inside workspace always scope to the exact file, never directory/**.
	if isProtected || isUnderWorkspacePath(workspace, canon) {
		verb := "Read"
		if kind == "fs_write" {
			verb = "Modify"
		}
		return &PermissionRule{
			ID:      NewRuleID(),
			Effect:  "allow",
			Kind:    kind,
			Pattern: slash,
			Label:   fmt.Sprintf("%s %s", verb, path.Base(slash)),
		}, true
	}

	// Outside workspace: if target is a directory, scope to dir/**; if it is a file
	// inside a specific directory (not filesystem root, not $HOME itself, not raw OS temp root),
	// scope to parentDir/** so sibling files in that external project work naturally.
	dir := canon
	if sp, hasGlob := staticGlobParent(canon); hasGlob && sp != "" {
		dir = sp
	} else if info, serr := os.Stat(canon); serr != nil || !info.IsDir() {
		dir = filepath.Dir(canon)
	}
	if IsSensitiveDaemonPath(dir) {
		return nil, false
	}
	if isBroadSystemDir(dir) {
		verb := "Read"
		if kind == "fs_write" {
			verb = "Modify"
		}
		return &PermissionRule{
			ID:      NewRuleID(),
			Effect:  "allow",
			Kind:    kind,
			Pattern: slash,
			Label:   fmt.Sprintf("%s %s", verb, slash),
		}, true
	}
	dirSlash := strings.TrimRight(filepath.ToSlash(dir), "/")
	verb := "Read in"
	if kind == "fs_write" {
		verb = "Write in"
	}
	return &PermissionRule{
		ID:      NewRuleID(),
		Effect:  "allow",
		Kind:    kind,
		Pattern: dirSlash + "/**",
		Label:   fmt.Sprintf("%s %s", verb, dirSlash),
	}, true
}

func isBroadSystemDir(dir string) bool {
	clean := filepath.Clean(normalizePlatformPath(dir))
	if filepath.Dir(clean) == clean {
		return true // "/" or "C:\"
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if hCanon, herr := canonicalOrParent(home); herr == nil && samePathPlatform(clean, hCanon) {
			return true
		}
		if samePathPlatform(clean, filepath.Clean(home)) {
			return true
		}
	}
	tmp := os.TempDir()
	if tmp != "" {
		if tCanon, terr := canonicalOrParent(tmp); terr == nil && samePathPlatform(clean, tCanon) {
			return true
		}
		if samePathPlatform(clean, filepath.Clean(tmp)) {
			return true
		}
	}
	slashed := strings.ToLower(filepath.ToSlash(clean))
	switch slashed {
	case "/tmp", "/var", "/var/tmp", "/private/tmp", "/etc", "/usr", "/users", "/home", "c:/users", "c:/windows":
		return true
	}
	return false
}

func samePathPlatform(a, b string) bool {
	a = normalizePlatformPath(a)
	b = normalizePlatformPath(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func isUnderWorkspacePath(workspace, target string) bool {
	if workspace == "" || target == "" {
		return false
	}
	workspace = normalizePlatformPath(workspace)
	target = normalizePlatformPath(target)
	wsCanon, err := canonicalOrParent(workspace)
	if err != nil {
		wsCanon = filepath.Clean(workspace)
	}
	tCanon, err := canonicalOrParent(target)
	if err != nil {
		tCanon = filepath.Clean(target)
	}
	return isUnder(wsCanon, tCanon)
}

func pathHasDotDotSegment(p string) bool {
	if !strings.Contains(p, "..") {
		return false
	}
	for _, seg := range splitPathSegments(p, pathAllowsBackslashSep(p)) {
		if seg == ".." {
			return true
		}
	}
	return false
}

// joinUncleanedAbs resolves p against cwd without calling filepath.Clean so
// intermediate segments before `..` (e.g. `evil_junction/../secret.txt`) stay
// visible for symlink/junction traversal checks before lexical normalization.
func joinUncleanedAbs(cwd, p string) string {
	p = normalizePlatformPath(strings.TrimSpace(p))
	if p == "" {
		return normalizePlatformPath(cwd)
	}
	if filepath.IsAbs(p) {
		return p
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	cwd = normalizePlatformPath(cwd)
	if cwd == "" {
		return p
	}
	return strings.TrimRight(cwd, `/\`) + string(filepath.Separator) + strings.TrimLeft(p, `/\`)
}

// resolvePathForPolicy behaves like resolvePath, except when p contains a `..`
// path segment it preserves raw segments without calling filepath.Clean so
// intermediate symlinks/junctions before `..` cannot be collapsed away before
// step-by-step confinement checks run.
func resolvePathForPolicy(cwd, p string) string {
	norm := normalizePlatformPath(p)
	if !pathHasDotDotSegment(norm) {
		return resolvePath(cwd, norm)
	}
	return joinUncleanedAbs(cwd, norm)
}

// canonicalizeForPolicy resolves p to its canonical path while preserving
// component-by-component symlink/junction resolution before any `..` segment.
func canonicalizeForPolicy(p string) (string, error) {
	norm := normalizePlatformPath(p)
	if !pathHasDotDotSegment(norm) {
		return canonicalOrParent(norm)
	}
	canon, _, err := canonicalizeStepByStep(norm, nil)
	return canon, err
}

// canonicalizeStepByStep resolves an absolute path component-by-component
// without lexically collapsing `..` past symlinks or Windows directory
// junctions.
//
// When roots is non-empty, strictlyUnder is true ONLY if:
//   - no `..` segment occurs before entering one of roots,
//   - once inside the matched root, every subsequent component (including
//     symlink/junction resolutions and `..` steps) stays strictly inside that
//     same root, and
//   - any trailing wildcard segments (which must contain no `..`) resolve
//     under that same root.
func canonicalizeStepByStep(rawAbs string, roots []string) (canonPath string, strictlyUnder bool, err error) {
	p := normalizePlatformPath(strings.TrimSpace(rawAbs))
	if p == "" {
		return "", false, fmt.Errorf("empty path")
	}
	if !filepath.IsAbs(p) {
		wd, werr := os.Getwd()
		if werr != nil || wd == "" {
			return "", false, fmt.Errorf("relative path %q cannot be resolved", rawAbs)
		}
		p = joinUncleanedAbs(wd, p)
	}
	if hasGlobTailTraversal(p) {
		return "", false, fmt.Errorf("wildcard path %q contains parent traversal after glob", rawAbs)
	}

	walkTarget := p
	globTail := ""
	if sp, tail, hasGlob, tailDotDot := splitStaticGlobPath(p); hasGlob {
		if tailDotDot {
			return "", false, fmt.Errorf("wildcard path %q contains parent traversal after glob", rawAbs)
		}
		walkTarget = sp
		globTail = tail
	}

	var canonRoots []string
	for _, r := range roots {
		nr := normalizePlatformPath(strings.TrimSpace(r))
		if nr == "" {
			continue
		}
		if rc, rerr := canonicalOrParent(nr); rerr == nil && rc != "" {
			canonRoots = append(canonRoots, filepath.Clean(rc))
		}
	}

	vol := filepath.VolumeName(walkTarget)
	rest := walkTarget[len(vol):]
	volRoot := vol + string(filepath.Separator)
	segs := splitPathSegments(rest, pathAllowsBackslashSep(walkTarget))

	cur := volRoot
	if c, cerr := canonical(cur); cerr == nil && c != "" {
		cur = c
	}

	activeRoot := ""
	escapedRoot := false
	updateRootState := func(pathNow string) {
		if len(canonRoots) == 0 || escapedRoot {
			return
		}
		if activeRoot == "" {
			for _, rc := range canonRoots {
				if isUnder(rc, pathNow) {
					activeRoot = rc
					return
				}
			}
			return
		}
		if !isUnder(activeRoot, pathNow) {
			escapedRoot = true
		}
	}
	updateRootState(cur)

	nonExistDepth := 0
	for _, seg := range segs {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(canonRoots) > 0 && activeRoot == "" {
				// Reject `..` traversal occurring before entering an allowed root
				// (e.g. `<daemonRoot>/slots/a/../../swarms/x/scratch/file`).
				escapedRoot = true
			}
			if nonExistDepth > 0 {
				cur = filepath.Dir(cur)
				nonExistDepth--
			} else {
				parent := filepath.Dir(cur)
				if c, cerr := canonical(parent); cerr == nil && c != "" {
					parent = c
				}
				cur = parent
			}
			updateRootState(cur)
			continue
		}

		if nonExistDepth > 0 {
			cur = filepath.Join(cur, seg)
			nonExistDepth++
			updateRootState(cur)
			continue
		}

		cand := filepath.Join(cur, seg)
		_, lerr := os.Lstat(cand)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				cur = cand
				nonExistDepth = 1
				updateRootState(cur)
				continue
			}
			return "", false, lerr
		}
		resolved, cerr := canonical(cand)
		if cerr != nil || resolved == "" {
			if cerr == nil {
				cerr = fmt.Errorf("failed to canonicalize %q", cand)
			}
			return "", false, cerr
		}
		cur = filepath.Clean(resolved)
		if _, serr := os.Lstat(cur); errors.Is(serr, os.ErrNotExist) {
			nonExistDepth = 1
		}
		updateRootState(cur)
	}

	finalPath := cur
	if globTail != "" {
		finalCand := filepath.Join(cur, globTail)
		resolvedGlob, gerr := canonicalOrParent(finalCand)
		if gerr != nil || resolvedGlob == "" {
			if gerr == nil {
				gerr = fmt.Errorf("failed to canonicalize wildcard %q", finalCand)
			}
			return "", false, gerr
		}
		finalPath = filepath.Clean(resolvedGlob)
		updateRootState(finalPath)
	}

	if len(canonRoots) == 0 {
		return finalPath, false, nil
	}
	return finalPath, !escapedRoot && activeRoot != "" && isUnder(activeRoot, finalPath), nil
}

func isAllowedInRoots(target string, roots ...string) bool {
	target = normalizePlatformPath(target)
	if pathHasDotDotSegment(target) {
		_, ok, err := canonicalizeStepByStep(target, roots)
		return err == nil && ok
	}
	tCanon, err := canonicalOrParent(target)
	if err != nil {
		return false
	}
	for _, r := range roots {
		r = normalizePlatformPath(strings.TrimSpace(r))
		if r == "" {
			continue
		}
		rCanon, rerr := canonicalOrParent(r)
		if rerr != nil {
			continue
		}
		if isUnder(rCanon, tCanon) {
			return true
		}
	}
	return false
}

func isLexicallyUnderRoots(target string, roots ...string) bool {
	if strings.TrimSpace(target) == "" || len(roots) == 0 {
		return false
	}
	normTarget := normalizePlatformPath(target)
	tAbs, err := filepath.Abs(normTarget)
	if err != nil {
		tAbs = filepath.Clean(normTarget)
	}
	for _, r := range roots {
		nr := normalizePlatformPath(strings.TrimSpace(r))
		if nr == "" {
			continue
		}
		rAbs, rErr := filepath.Abs(nr)
		if rErr == nil && isUnder(rAbs, tAbs) {
			return true
		}
		if rCanon, cErr := canonicalOrParent(nr); cErr == nil && isUnder(rCanon, tAbs) {
			return true
		}
	}
	return false
}

// ProposeNetRule builds a scoped network allow rule for an external host.
func ProposeNetRule(hostOrAddr string) (*PermissionRule, bool) {
	rawHost, _ := splitHostPortLoose(hostOrAddr)
	h := normalizeHostForSSRF(rawHost)
	if h == "" || h == "*" {
		return nil, false
	}
	if isCloudMetadataHost(h) || isLoopbackHost(h) || strings.HasSuffix(h, ".localhost") {
		return nil, false
	}
	if addr, ok := parseNormalizedAddr(h); ok && isPrivateOrReservedAddr(addr) {
		return nil, false
	}
	return &PermissionRule{
		ID:      NewRuleID(),
		Effect:  "allow",
		Kind:    "net",
		Pattern: h,
		Label:   "Allow network access to " + h,
	}, true
}

// ProposeExecRule builds a safe command-prefix PermissionRule when argv is safe
// to generalize, returning (nil, false) for shell wrappers, eval/xargs, bare rm,
// privilege escalation, and inline code flags (-c / -e).
func ProposeExecRule(argv []string) (*PermissionRule, bool) {
	unwrapped, wrapperBlocked := unwrapExecArgv(argv)
	if wrapperBlocked || len(unwrapped) == 0 {
		return nil, false
	}
	bin := baseProgName(unwrapped[0])
	if isNonPersistableBinary(bin) {
		return nil, false
	}
	if isInlineEvalInvocation(bin, unwrapped[1:]) {
		return nil, false
	}
	prefix := buildSafeExecPrefix(bin, unwrapped)
	if prefix == "" {
		return nil, false
	}
	return &PermissionRule{
		ID:      NewRuleID(),
		Effect:  "allow",
		Kind:    "exec",
		Pattern: prefix,
		Label:   "Allow running " + prefix,
	}, true
}

func baseProgName(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	b := filepath.Base(strings.ReplaceAll(p, `\`, string(filepath.Separator)))
	lower := strings.ToLower(b)
	for _, ext := range []string{".exe", ".cmd", ".bat", ".com"} {
		if strings.HasSuffix(lower, ext) {
			return lower[:len(lower)-len(ext)]
		}
	}
	return lower
}

func isNonPersistableBinary(bin string) bool {
	switch strings.ToLower(bin) {
	case "", "sh", "bash", "zsh", "dash", "ksh", "ash", "fish", "csh", "tcsh", "unish",
		"cmd", "powershell", "pwsh", "osascript", "wscript", "cscript",
		"eval", "exec", "source", ".", "xargs", "env", "command", "builtin", "nohup",
		"rm", "rmdir", "del", "erase", "shred", "dd", "mkfs", "fdisk", "diskutil", "format",
		"sudo", "su", "doas", "pkexec", "runas", "kill", "pkill", "killall", "taskkill":
		return true
	default:
		return false
	}
}

func isShellInterpreterBinary(bin string) bool {
	switch strings.ToLower(bin) {
	case "sh", "bash", "zsh", "dash", "ksh", "ash", "fish", "csh", "tcsh", "unish",
		"cmd", "powershell", "pwsh", "eval", "source", ".":
		return true
	default:
		return false
	}
}

func isInlineEvalInvocation(bin string, args []string) bool {
	switch bin {
	case "node", "bun", "deno", "python", "python3", "perl", "ruby", "php":
		for _, a := range args {
			switch a {
			case "-e", "--eval", "-p", "--print", "-c":
				return true
			}
		}
	}
	return false
}

var subcommandCLIs = map[string]bool{
	"git": true, "gh": true, "docker": true, "podman": true, "kubectl": true,
	"helm": true, "terraform": true, "tofu": true, "npm": true, "pnpm": true,
	"yarn": true, "bun": true, "cargo": true, "go": true, "pip": true, "pip3": true,
	"uv": true, "poetry": true, "brew": true, "apt": true, "apt-get": true,
	"apk": true, "dnf": true, "yum": true, "pacman": true, "winget": true, "choco": true,
	"aws": true, "gcloud": true, "az": true, "vercel": true, "netlify": true,
	"railway": true, "fly": true, "flyctl": true, "supabase": true, "wrangler": true,
}

func buildSafeExecPrefix(bin string, argv []string) string {
	rawCmd := argv[0]
	// Relative scripts like ./deploy.sh keep their relative script token.
	cmdToken := bin
	if strings.HasPrefix(rawCmd, "./") || strings.HasPrefix(rawCmd, `.\\`) {
		cmdToken = filepath.ToSlash(rawCmd)
	}
	if !subcommandCLIs[bin] {
		return cmdToken
	}
	sub, rest := extractCLISubcommand(bin, argv[1:])
	if sub == "" {
		return cmdToken
	}
	// Two-level subcommands (e.g. `gh pr merge`, `git stash drop`, `npm run build`).
	switch bin {
	case "gh", "docker", "kubectl", "aws", "gcloud", "az":
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") && isSafeIdentToken(rest[0]) {
			return cmdToken + " " + sub + " " + rest[0]
		}
	}
	return cmdToken + " " + sub
}

func isSafeIdentToken(s string) bool {
	if s == "" || len(s) > 40 {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == ':' {
			continue
		}
		return false
	}
	return true
}

func extractCLISubcommand(bin string, args []string) (string, []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return "", nil
		}
		if strings.HasPrefix(a, "-") {
			// Skip flag arguments for common global CLI options.
			if bin == "git" && (a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree") {
				i++
			}
			continue
		}
		if isSafeIdentToken(a) {
			return a, args[i+1:]
		}
		return "", nil
	}
	return "", nil
}

// unwrapExecArgv strips benign command modifiers (`nice`, `time`, `timeout <dur>`)
// and detects non-persistable wrappers (`env`, `command`, `nohup`, `xargs`, shells).
func unwrapExecArgv(argv []string) ([]string, bool) {
	cur := argv
	// Strip leading VAR=VAL tokens if present.
	for len(cur) > 0 && isEnvAssignToken(cur[0]) {
		cur = cur[1:]
	}
	if len(cur) == 0 {
		return nil, true
	}
	bin := baseProgName(cur[0])
	switch bin {
	case "env", "command", "builtin", "nohup", "xargs":
		return cur, true
	case "nice":
		i := 1
		if i < len(cur) && (cur[i] == "-n" || strings.HasPrefix(cur[i], "-")) {
			if cur[i] == "-n" && i+1 < len(cur) {
				i += 2
			} else {
				i++
			}
		}
		if i < len(cur) {
			return unwrapExecArgv(cur[i:])
		}
		return cur, true
	case "timeout":
		// timeout [flags] DURATION COMMAND...
		i := 1
		for i < len(cur) && strings.HasPrefix(cur[i], "-") {
			if (cur[i] == "-k" || cur[i] == "-s") && i+1 < len(cur) {
				i += 2
			} else {
				i++
			}
		}
		if i+1 < len(cur) {
			return unwrapExecArgv(cur[i+1:])
		}
		return cur, true
	}
	return cur, false
}

func isEnvAssignToken(s string) bool {
	eq := strings.IndexByte(s, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		ch := s[i]
		if i == 0 {
			if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_') {
				return false
			}
		} else {
			if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_') {
				return false
			}
		}
	}
	return true
}

// EvaluateMCPToolCall evaluates an MCP tool or resource invocation against
// Kind:"mcp" permission rules (strict Deny > Ask > Allow) and accessMode.
//
// Tool-level allow rules such as Kind:"tool" Pattern:"call_mcp_tool" NEVER
// bypass Kind:"mcp" evaluation.
// Baseline:
//   - "ask"  -> VerdictAsk
//   - "auto" -> VerdictAsk
//   - "full" -> VerdictAllow (unless an explicit Deny or Ask rule matches)
func EvaluateMCPToolCall(server, tool, accessMode string, rules []PermissionRule) PolicyEvaluation {
	srv := strings.TrimSpace(server)
	tl := strings.TrimSpace(tool)
	mode := strings.ToLower(strings.TrimSpace(accessMode))
	if mode == "" {
		mode = "auto"
	}
	if srv == "" || tl == "" {
		return PolicyEvaluation{
			Verdict: VerdictDeny,
			Meta: ToolApprovalMeta{
				Capability: "mcp",
				Target:     strings.Trim(srv+"/"+tl, "/"),
				Reason:     "MCP server name and tool name are required",
				Risk:       "high",
				AccessMode: mode,
			},
		}
	}

	target := srv + "/" + tl
	proposed := &PermissionRule{
		ID:      NewRuleID(),
		Effect:  "allow",
		Kind:    "mcp",
		Pattern: target,
		Label:   fmt.Sprintf("Allow MCP %s/%s", srv, tl),
	}
	alternate := &PermissionRule{
		ID:      NewRuleID(),
		Effect:  "allow",
		Kind:    "mcp",
		Pattern: srv + "/*",
		Label:   fmt.Sprintf("Allow all tools on MCP server %s", srv),
	}
	callGrant := PermissionRule{Effect: "allow", Kind: "mcp", Pattern: target}

	eff, matched := MatchRules(rules, "mcp", target, "")
	switch eff {
	case "deny":
		return PolicyEvaluation{
			Verdict: VerdictDeny,
			Meta: ToolApprovalMeta{
				Capability: "mcp",
				Target:     target,
				Reason:     fmt.Sprintf("MCP call %q blocked by permission rule %q", target, matched.Pattern),
				Risk:       "high",
				AccessMode: mode,
			},
		}
	case "ask":
		return PolicyEvaluation{
			Verdict: VerdictAsk,
			Meta: ToolApprovalMeta{
				Capability:      "mcp",
				Target:          target,
				Reason:          fmt.Sprintf("Permission rule %q requires confirmation before calling MCP %s", matched.Pattern, target),
				Risk:            "medium",
				AccessMode:      mode,
				ProposedRule:    proposed,
				AlternateRule:   alternate,
				CanAllowSession: true,
				CanAllowAlways:  true,
				CallGrants:      []PermissionRule{callGrant},
			},
		}
	case "allow":
		return PolicyEvaluation{
			Verdict: VerdictAllow,
			Meta: ToolApprovalMeta{
				Capability: "mcp",
				Target:     target,
				CallGrants: []PermissionRule{callGrant},
			},
		}
	}

	if mode == "full" {
		return PolicyEvaluation{
			Verdict: VerdictAllow,
			Meta: ToolApprovalMeta{
				Capability: "mcp",
				Target:     target,
			},
		}
	}

	reason := fmt.Sprintf("Calling MCP tool %q on server %q requires approval", tl, srv)
	if tl == "$list_resources" {
		reason = fmt.Sprintf("Listing MCP resources on server %q requires approval", srv)
	} else if tl == "$read_resource" {
		reason = fmt.Sprintf("Reading MCP resource from server %q requires approval", srv)
	}
	return PolicyEvaluation{
		Verdict: VerdictAsk,
		Meta: ToolApprovalMeta{
			Capability:      "mcp",
			Target:          target,
			Reason:          reason,
			Risk:            "medium",
			AccessMode:      mode,
			ProposedRule:    proposed,
			AlternateRule:   alternate,
			CanAllowSession: true,
			CanAllowAlways:  true,
			CallGrants:      []PermissionRule{callGrant},
		},
	}
}

// EvaluateToolCall evaluates a pre-tool call in cmd/daemon against:
//  1. ProjectReadOnly / extraReadOnlyRoots hard blocks on writes
//  2. Explicit Deny / Ask / Allow rules in rules (SessionGrants ∪ PermissionRules)
//  3. AccessMode baseline ("full", "auto", "ask")
func EvaluateToolCall(
	toolName string,
	rawArgs json.RawMessage,
	accessMode string,
	workspace string,
	brainDir string,
	projectReadOnly bool,
	rules []PermissionRule,
) PolicyEvaluation {
	return EvaluateToolCallWithExtraRO(toolName, rawArgs, accessMode, workspace, brainDir, projectReadOnly, rules, nil)
}

// EvaluateToolCallWithExtraRO is EvaluateToolCall with optional strictly
// read-only extra roots (e.g. <daemonRoot>/mcp/ for lazy MCP tool schemas).
func EvaluateToolCallWithExtraRO(
	toolName string,
	rawArgs json.RawMessage,
	accessMode string,
	workspace string,
	brainDir string,
	projectReadOnly bool,
	rules []PermissionRule,
	extraReadOnlyRoots []string,
) PolicyEvaluation {
	return EvaluateToolCallWithRoots(toolName, rawArgs, accessMode, workspace, brainDir, projectReadOnly, rules, extraReadOnlyRoots, nil)
}

// ToolPolicyOptions carries optional session-scoped policy extensions for
// pre-tool evaluation (extra read-only/scratch roots, blocked loopback ports,
// HarnessAssistant CLI binary awareness, and host high-risk guard policies).
type ToolPolicyOptions struct {
	ExtraReadOnlyRoots           []string
	ExtraScratchRoots            []string
	BlockedLoopbackPorts         []int
	HarnessAssistant             bool
	AllowedCLIExe                string
	SensitiveDaemonReadPolicy    string // "" | "ask" | "allow" | "deny" (default "ask")
	ShellPipeToInterpreterPolicy string // "" | "ask" | "allow" | "deny" (default "ask")
}

// EvaluateToolCallWithRoots is EvaluateToolCall with optional strictly
// read-only extra roots (e.g. <daemonRoot>/mcp/) and writable extra scratch
// roots (e.g. <daemonRoot>/swarms/<swarmId>/scratch).
func EvaluateToolCallWithRoots(
	toolName string,
	rawArgs json.RawMessage,
	accessMode string,
	workspace string,
	brainDir string,
	projectReadOnly bool,
	rules []PermissionRule,
	extraReadOnlyRoots []string,
	extraScratchRoots []string,
) PolicyEvaluation {
	return EvaluateToolCallWithOptions(toolName, rawArgs, accessMode, workspace, brainDir, projectReadOnly, rules, ToolPolicyOptions{
		ExtraReadOnlyRoots: extraReadOnlyRoots,
		ExtraScratchRoots:  extraScratchRoots,
	})
}

// EvaluateToolCallWithOptions is EvaluateToolCallWithRoots extended with
// BlockedLoopbackPorts and HarnessAssistant CLI options.
func EvaluateToolCallWithOptions(
	toolName string,
	rawArgs json.RawMessage,
	accessMode string,
	workspace string,
	brainDir string,
	projectReadOnly bool,
	rules []PermissionRule,
	opts ToolPolicyOptions,
) PolicyEvaluation {
	canonicalTool := strings.ToLower(strings.TrimSpace(toolName))

	// Check explicit tool-level rule first if any (Deny > Ask > Allow).
	toolRuleEff, toolRuleMatch := MatchRules(rules, "tool", canonicalTool, workspace)
	if toolRuleEff == "deny" {
		return PolicyEvaluation{
			Verdict: VerdictDeny,
			Meta: ToolApprovalMeta{
				Capability: "tool",
				Target:     canonicalTool,
				Reason:     fmt.Sprintf("Blocked by permission rule %q", toolRuleMatch.Pattern),
			},
		}
	}

	canonArgs, canonErr := CanonicalizeToolArgsForTool(canonicalTool, rawArgs)
	if canonErr != nil {
		return PolicyEvaluation{
			Verdict: VerdictDeny,
			Meta: ToolApprovalMeta{
				Capability: "tool",
				Target:     canonicalTool,
				Reason:     fmt.Sprintf("Invalid tool arguments: %v", canonErr),
			},
		}
	}

	var argMap map[string]any
	if len(canonArgs) > 0 && !bytes.Equal(canonArgs, []byte("null")) {
		_ = json.Unmarshal(canonArgs, &argMap)
	}
	strArg := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := argMap[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}

	switch canonicalTool {
	case "call_mcp_tool":
		// tool:"call_mcp_tool" allow rules MUST NEVER bypass Kind:"mcp" evaluation.
		ev := EvaluateMCPToolCall(strArg("server_name", "server"), strArg("tool_name", "tool"), accessMode, rules)
		if toolRuleEff == "ask" && ev.Verdict == VerdictAllow {
			ev.Verdict = VerdictAsk
			ev.Meta.Reason = fmt.Sprintf("Permission rule %q requires confirmation before calling MCP %s", toolRuleMatch.Pattern, ev.Meta.Target)
		}
		return ev

	case "list_resources":
		ev := EvaluateMCPToolCall(strArg("server_name", "server"), "$list_resources", accessMode, rules)
		if toolRuleEff == "ask" && ev.Verdict == VerdictAllow {
			ev.Verdict = VerdictAsk
			ev.Meta.Reason = fmt.Sprintf("Permission rule %q requires confirmation before listing MCP resources", toolRuleMatch.Pattern)
		}
		return ev

	case "read_resource":
		ev := EvaluateMCPToolCall(strArg("server_name", "server"), "$read_resource", accessMode, rules)
		if toolRuleEff == "ask" && ev.Verdict == VerdictAllow {
			ev.Verdict = VerdictAsk
			ev.Meta.Reason = fmt.Sprintf("Permission rule %q requires confirmation before reading MCP resource", toolRuleMatch.Pattern)
		}
		return ev

	case "mcp_tool_schema":
		if toolRuleEff == "allow" {
			return PolicyEvaluation{Verdict: VerdictAllow}
		}
		if toolRuleEff != "ask" && (accessMode == "full" || accessMode == "auto") {
			return PolicyEvaluation{Verdict: VerdictAllow}
		}

	case "read", "glob", "search", "inspect":
		p := strArg("path")
		resolved := workspace
		if p != "" {
			resolved = resolvePathForPolicy(workspace, p)
		}
		return EvaluateFSCheckWithOptions("fs_read", canonicalTool, resolved, p, accessMode, workspace, brainDir, projectReadOnly, rules, opts)

	case "inspect_images":
		return evaluateInspectImagesCall(argMap, toolRuleEff, toolRuleMatch, accessMode, workspace, brainDir, projectReadOnly, rules, opts)

	case "write", "edit":
		p := strArg("path")
		if p == "" {
			if toolRuleEff != "ask" && (accessMode == "full" || accessMode == "auto") {
				return PolicyEvaluation{Verdict: VerdictAllow}
			}
		} else {
			resolved := resolvePathForPolicy(workspace, p)
			return EvaluateFSCheckWithOptions("fs_write", canonicalTool, resolved, p, accessMode, workspace, brainDir, projectReadOnly, rules, opts)
		}

	case "fetch_url":
		rawURL := strArg("url")
		return evaluateFetchURLCheck(rawURL, accessMode, workspace, rules, opts.BlockedLoopbackPorts)

	case "bash":
		cmd := strArg("command")
		return EvaluateShellCommandWithOptions(cmd, workspace, workspace, brainDir, accessMode, projectReadOnly, rules, opts)

	case "run_code":
		wd := strArg("work_dir")
		if wd != "" {
			resolved := resolvePathForPolicy(workspace, wd)
			wdEval := EvaluateFSCheckWithOptions("fs_read", "run_code", resolved, wd, accessMode, workspace, brainDir, projectReadOnly, rules, opts)
			if wdEval.Verdict != VerdictAllow {
				return wdEval
			}
		}
		if toolRuleEff == "allow" {
			return PolicyEvaluation{Verdict: VerdictAllow}
		}
		if toolRuleEff != "ask" && isPolicyReadOnlyPTC(canonArgs) {
			// Read-only in-process QuickJS PTC executes with zero OS/shell/write
			// access and enforces CheckReadPolicy + Sandbox on every nested read.
			return PolicyEvaluation{Verdict: VerdictAllow}
		}
		if toolRuleEff != "ask" && (accessMode == "full" || accessMode == "auto") {
			// In auto mode, run_code launches cleanly because QuickJS + unish.Jail
			// enforce live mid-execution Approver gates on outside FS, protected paths,
			// network hosts, and $ / child_process commands.
			return PolicyEvaluation{Verdict: VerdictAllow}
		}
		rule := &PermissionRule{
			ID:      NewRuleID(),
			Effect:  "allow",
			Kind:    "tool",
			Pattern: "run_code",
			Label:   "Allow running JavaScript in workspace",
		}
		return PolicyEvaluation{
			Verdict: VerdictAsk,
			Meta: ToolApprovalMeta{
				Capability:      "exec",
				Target:          ClipLabel(strArg("code")),
				Reason:          "Ask for approval mode requires confirmation before running JavaScript",
				Risk:            "medium",
				AccessMode:      "ask",
				ProposedRule:    rule,
				CanAllowSession: true,
				CanAllowAlways:  true,
			},
		}

	case "widget_set":
		if srcFile := strArg("src_file"); srcFile != "" {
			resolved := resolvePathForPolicy(workspace, srcFile)
			fsEval := EvaluateFSCheckWithOptions("fs_read", "widget_set", resolved, srcFile, accessMode, workspace, brainDir, projectReadOnly, rules, opts)
			if fsEval.Verdict != VerdictAllow {
				return fsEval
			}
		}
		if toolRuleEff == "allow" {
			return PolicyEvaluation{Verdict: VerdictAllow}
		}
		if toolRuleEff != "ask" && (accessMode == "full" || accessMode == "auto") {
			return PolicyEvaluation{Verdict: VerdictAllow}
		}

	case "web_search":
		allNetAllowed := true
		explicitNetAsk := false
		for _, searchHost := range webSearchHosts {
			eff, r := matchNetRulesHostPort(rules, searchHost, "443", workspace)
			if eff == "deny" {
				return PolicyEvaluation{
					Verdict: VerdictDeny,
					Meta: ToolApprovalMeta{
						Capability: "net",
						Target:     searchHost,
						Reason:     fmt.Sprintf("Network access to %q blocked by rule %q", searchHost, r.Pattern),
					},
				}
			}
			if eff == "ask" {
				explicitNetAsk = true
			}
			if eff != "allow" {
				allNetAllowed = false
			}
		}
		if explicitNetAsk {
			return PolicyEvaluation{
				Verdict: VerdictAsk,
				Meta: ToolApprovalMeta{
					Capability:      "net",
					Target:          "web_search",
					Reason:          "Web search requires approval due to a matching network ask rule",
					Risk:            "low",
					AccessMode:      accessMode,
					CanAllowSession: false,
					CanAllowAlways:  false,
				},
			}
		}
		if allNetAllowed && toolRuleEff != "ask" {
			return PolicyEvaluation{Verdict: VerdictAllow}
		}
		if toolRuleEff == "allow" {
			return PolicyEvaluation{Verdict: VerdictAllow}
		}
		if toolRuleEff != "ask" && (accessMode == "full" || accessMode == "auto") {
			return PolicyEvaluation{Verdict: VerdictAllow}
		}

	case "explore", "bg_await", "bg_check", "bg_cancel",
		"invoke_subagent", "send_message", "await_subagents", "manage_subagents",
		"swarm", "post_message", "read_board", "swarm_wait", "swarm_plan",
		"question", "todo", "session_history", "message_user",
		"widget_list", "widget_lint", "widget_read", "widget_edit",
		"app_stage", "app_manifest_set", "app_backend_test", "app_frontend_lint", "app_deploy", "app_server_logs":
		if toolRuleEff == "allow" {
			return PolicyEvaluation{Verdict: VerdictAllow}
		}
		if toolRuleEff != "ask" && (accessMode == "full" || accessMode == "auto") {
			return PolicyEvaluation{Verdict: VerdictAllow}
		}
	}

	// Fallback ("ask" mode on tools not already matched by an explicit allow rule,
	// or custom/unknown tools). Eager mcp_* tools must NEVER be auto-allowed by a
	// generic Kind:"tool" rule (callers with wireName->(server,tool) mapping should
	// call EvaluateMCPToolCall directly).
	if strings.HasPrefix(canonicalTool, "mcp_") && canonicalTool != "mcp_tool_schema" {
		if toolRuleEff != "ask" && accessMode == "full" {
			return PolicyEvaluation{Verdict: VerdictAllow}
		}
		return PolicyEvaluation{
			Verdict: VerdictAsk,
			Meta: ToolApprovalMeta{
				Capability:      "mcp",
				Target:          canonicalTool,
				Reason:          fmt.Sprintf("Calling MCP tool %q requires approval", canonicalTool),
				Risk:            "medium",
				AccessMode:      accessMode,
				CanAllowSession: false,
				CanAllowAlways:  false,
			},
		}
	}
	if toolRuleEff == "allow" {
		return PolicyEvaluation{Verdict: VerdictAllow}
	}
	if toolRuleEff != "ask" && accessMode == "full" {
		return PolicyEvaluation{Verdict: VerdictAllow}
	}
	displayTool := humanToolName(canonicalTool)
	toolLabel := "Allow tool " + displayTool
	if displayTool != canonicalTool {
		toolLabel = "Allow " + displayTool
	}
	prop := &PermissionRule{
		ID:      NewRuleID(),
		Effect:  "allow",
		Kind:    "tool",
		Pattern: canonicalTool,
		Label:   toolLabel,
	}
	return PolicyEvaluation{
		Verdict: VerdictAsk,
		Meta: ToolApprovalMeta{
			Capability:      "tool",
			Target:          canonicalTool,
			Reason:          fmt.Sprintf("Ask for approval mode requires confirmation to run %s", displayTool),
			Risk:            "low",
			AccessMode:      accessMode,
			ProposedRule:    prop,
			CanAllowSession: true,
			CanAllowAlways:  true,
		},
	}
}

func evaluateFSCheck(
	capKind string, // "fs_read" | "fs_write"
	toolName string,
	resolvedPath string,
	rawPath string,
	accessMode string,
	workspace string,
	brainDir string,
	projectReadOnly bool,
	rules []PermissionRule,
) PolicyEvaluation {
	return EvaluateFSCheckWithReadOnly(capKind, toolName, resolvedPath, rawPath, accessMode, workspace, brainDir, projectReadOnly, rules, nil)
}

// EvaluateFSCheckWithReadOnly evaluates a filesystem read/write check while
// enforcing extraReadOnlyRoots: reads inside extraReadOnlyRoots return
// VerdictAllow (unless explicitly denied/asked or escaping via symlink), and
// writes inside extraReadOnlyRoots ALWAYS return VerdictDeny in every access mode.
func EvaluateFSCheckWithReadOnly(
	capKind string, // "fs_read" | "fs_write"
	toolName string,
	resolvedPath string,
	rawPath string,
	accessMode string,
	workspace string,
	brainDir string,
	projectReadOnly bool,
	rules []PermissionRule,
	extraReadOnlyRoots []string,
) PolicyEvaluation {
	return EvaluateFSCheckWithRoots(capKind, toolName, resolvedPath, rawPath, accessMode, workspace, brainDir, projectReadOnly, rules, extraReadOnlyRoots, nil)
}

// EvaluateFSCheckWithRoots evaluates a filesystem read/write check while
// enforcing extraReadOnlyRoots (strictly read-only, e.g. <daemonRoot>/mcp/)
// and extraScratchRoots (shared writable scratch, e.g. Swarm scratch, treated
// identically to brainDir with strict lexical+canonical symlink containment).
func EvaluateFSCheckWithRoots(
	capKind string, // "fs_read" | "fs_write"
	toolName string,
	resolvedPath string,
	rawPath string,
	accessMode string,
	workspace string,
	brainDir string,
	projectReadOnly bool,
	rules []PermissionRule,
	extraReadOnlyRoots []string,
	extraScratchRoots []string,
) PolicyEvaluation {
	return EvaluateFSCheckWithOptions(capKind, toolName, resolvedPath, rawPath, accessMode, workspace, brainDir, projectReadOnly, rules, ToolPolicyOptions{
		ExtraReadOnlyRoots: extraReadOnlyRoots,
		ExtraScratchRoots:  extraScratchRoots,
	})
}

// EvaluateFSCheckWithOptions is EvaluateFSCheckWithRoots extended with
// host guard policies (e.g. SensitiveDaemonReadPolicy).
func EvaluateFSCheckWithOptions(
	capKind string, // "fs_read" | "fs_write"
	toolName string,
	resolvedPath string,
	rawPath string,
	accessMode string,
	workspace string,
	brainDir string,
	projectReadOnly bool,
	rules []PermissionRule,
	opts ToolPolicyOptions,
) PolicyEvaluation {
	extraReadOnlyRoots := opts.ExtraReadOnlyRoots
	extraScratchRoots := opts.ExtraScratchRoots
	forWrite := capKind == "fs_write"
	resolvedPath = normalizePlatformPath(resolvedPath)
	workspace = normalizePlatformPath(workspace)
	brainDir = normalizePlatformPath(brainDir)
	// Preserve uncleaned `..` segments when a caller pre-cleaned resolvedPath via
	// filepath.Join so intermediate symlinks/junctions before `..` remain visible.
	if !pathHasDotDotSegment(resolvedPath) && pathHasDotDotSegment(rawPath) {
		normRaw := normalizePlatformPath(rawPath)
		if filepath.IsAbs(normRaw) {
			resolvedPath = normRaw
		} else if workspace != "" && samePathPlatform(resolvedPath, filepath.Join(workspace, normRaw)) {
			resolvedPath = joinUncleanedAbs(workspace, normRaw)
		}
	}
	globTailTraversal := hasGlobTailTraversal(rawPath) || hasGlobTailTraversal(resolvedPath)

	// -1. Local daemon admin IPC descriptor (admin-ipc.json) is ALWAYS denied
	//     in every session and access mode.
	if isAdminIPCFilePath(resolvedPath) || (rawPath != "" && isAdminIPCFilePath(rawPath)) {
		return PolicyEvaluation{
			Verdict:         VerdictDeny,
			sensitiveDaemon: true,
			Meta: ToolApprovalMeta{
				Capability: capKind,
				Target:     resolvedPath,
				Reason:     fmt.Sprintf("Protected daemon secret path: accessing %q is not allowed", nonEmpty(rawPath, resolvedPath)),
			},
		}
	}
	// -0.5. HarnessAssistant sessions NEVER access hard-blocked daemon secret files
	//       (secrets.enc, mcp_secrets.json, mcp_oauth_tokens.json, config.json, *.key/*.pem, etc.)
	//       regardless of SensitiveDaemonReadPolicy or access mode.
	if opts.HarnessAssistant && (IsHardBlockedDaemonSecretPath(resolvedPath) || (rawPath != "" && IsHardBlockedDaemonSecretPath(rawPath))) {
		return PolicyEvaluation{
			Verdict:         VerdictDeny,
			sensitiveDaemon: true,
			Meta: ToolApprovalMeta{
				Capability: capKind,
				Target:     resolvedPath,
				Reason:     fmt.Sprintf("Protected daemon secret path: accessing %q is not allowed", nonEmpty(rawPath, resolvedPath)),
			},
		}
	}

	// 0. Extra strictly read-only roots (e.g. <daemonRoot>/mcp/, <daemonRoot>/logs/):
	//    - Hard-blocked daemon secret paths are NEVER exempted by extra roots.
	//    - Symlink escaping out of extraReadOnlyRoots -> VerdictDeny
	//    - Any write under extraReadOnlyRoots -> HARD VerdictDeny in ALL modes
	//    - Read under extraReadOnlyRoots -> VerdictAllow unless explicit fs_read Deny/Ask
	if len(extraReadOnlyRoots) > 0 {
		inExtraRORaw := isLexicallyUnderRoots(resolvedPath, extraReadOnlyRoots...)
		inExtraROCanon := !globTailTraversal && isAllowedInRoots(resolvedPath, extraReadOnlyRoots...)
		if (inExtraRORaw || inExtraROCanon) && (IsHardBlockedDaemonSecretPath(resolvedPath) || (rawPath != "" && IsHardBlockedDaemonSecretPath(rawPath))) {
			return PolicyEvaluation{
				Verdict:         VerdictDeny,
				sensitiveDaemon: true,
				Meta: ToolApprovalMeta{
					Capability: capKind,
					Target:     resolvedPath,
					Reason:     fmt.Sprintf("Protected daemon secret path: accessing %q is not allowed", nonEmpty(rawPath, resolvedPath)),
				},
			}
		}
		if inExtraRORaw && !inExtraROCanon {
			return PolicyEvaluation{
				Verdict: VerdictDeny,
				Meta: ToolApprovalMeta{
					Capability: capKind,
					Target:     resolvedPath,
					Reason:     fmt.Sprintf("Path %q escapes read-only root via symlink", nonEmpty(rawPath, resolvedPath)),
				},
			}
		}
		if forWrite && (inExtraROCanon || inExtraRORaw) {
			return PolicyEvaluation{
				Verdict: VerdictDeny,
				Meta: ToolApprovalMeta{
					Capability: capKind,
					Target:     resolvedPath,
					Reason:     fmt.Sprintf("Read-only root: modifying %q is not allowed", nonEmpty(rawPath, resolvedPath)),
				},
			}
		}
		if !forWrite && inExtraROCanon {
			// Block symlink placed at a sensitive daemon path pointing into extraReadOnlyRoots.
			if !inExtraRORaw && (IsSensitiveDaemonPath(resolvedPath) || (rawPath != "" && IsSensitiveDaemonPath(rawPath))) {
				// Fall through to sensitive daemon path handling below.
			} else {
				if eff, r := MatchRules(rules, "fs_read", resolvedPath, workspace); eff == "deny" {
					return PolicyEvaluation{
						Verdict: VerdictDeny,
						Meta: ToolApprovalMeta{
							Capability: "fs_read",
							Target:     resolvedPath,
							Reason:     fmt.Sprintf("Permission denied by rule %q", r.Pattern),
						},
					}
				} else if eff == "ask" {
					prop, ok := ProposePathRule("fs_read", resolvedPath, workspace, false)
					return PolicyEvaluation{
						Verdict:         VerdictAsk,
						explicitRuleAsk: true,
						Meta: ToolApprovalMeta{
							Capability:      "fs_read",
							Target:          nonEmpty(rawPath, resolvedPath),
							Reason:          fmt.Sprintf("Permission rule %q requires confirmation before reading %q", r.Pattern, nonEmpty(rawPath, resolvedPath)),
							Risk:            "medium",
							AccessMode:      accessMode,
							ProposedRule:    prop,
							CanAllowSession: ok,
							CanAllowAlways:  ok,
							CallGrants:      []PermissionRule{{Effect: "allow", Kind: "fs_read", Pattern: filepath.ToSlash(resolvedPath)}},
						},
					}
				}
				return PolicyEvaluation{Verdict: VerdictAllow}
			}
		}
	}

	inExtraScratchLex := len(extraScratchRoots) > 0 && isLexicallyUnderRoots(resolvedPath, extraScratchRoots...)
	inExtraScratchCanon := !globTailTraversal && len(extraScratchRoots) > 0 && isAllowedInRoots(resolvedPath, extraScratchRoots...)
	if (inExtraScratchLex || inExtraScratchCanon) && (IsHardBlockedDaemonSecretPath(resolvedPath) || (rawPath != "" && IsHardBlockedDaemonSecretPath(rawPath))) {
		return PolicyEvaluation{
			Verdict:         VerdictDeny,
			sensitiveDaemon: true,
			Meta: ToolApprovalMeta{
				Capability: capKind,
				Target:     resolvedPath,
				Reason:     fmt.Sprintf("Protected daemon secret path: accessing %q is not allowed", nonEmpty(rawPath, resolvedPath)),
			},
		}
	}
	if inExtraScratchLex && !inExtraScratchCanon {
		return PolicyEvaluation{
			Verdict: VerdictDeny,
			Meta: ToolApprovalMeta{
				Capability: capKind,
				Target:     resolvedPath,
				Reason:     fmt.Sprintf("Path %q escapes scratch root via symlink", nonEmpty(rawPath, resolvedPath)),
			},
		}
	}

	inBrainCanon := !globTailTraversal && brainDir != "" && isAllowedInRoots(resolvedPath, brainDir)
	inBrainLex := brainDir != "" && isLexicallyUnderRoots(resolvedPath, brainDir)
	inWorkspace := !globTailTraversal && workspace != "" && isAllowedInRoots(resolvedPath, workspace)
	if inBrainLex && !inBrainCanon {
		canonTarget, canonErr := canonicalizeForPolicy(resolvedPath)
		if !inWorkspace || canonErr != nil || IsSensitiveDaemonPath(canonTarget) {
			return PolicyEvaluation{
				Verdict: VerdictDeny,
				Meta: ToolApprovalMeta{
					Capability: capKind,
					Target:     resolvedPath,
					Reason:     fmt.Sprintf("Path %q escapes brain root via symlink", nonEmpty(rawPath, resolvedPath)),
				},
			}
		}
	}
	inBrain := inBrainCanon || inExtraScratchCanon
	inBrainExempt := (inBrainCanon && inBrainLex) || (inExtraScratchCanon && inExtraScratchLex)

	// 0.5. Sensitive daemon paths (<daemonRoot> outside brain/<sid> and mcp/,
	//      plus /.indirect-code/, mcp_secrets.json, mcp_oauth_tokens.json,
	//      slot config.json/projects.json, mcp_pids):
	//      - Exemption requires BOTH lexical path and canonical target inside brainDir
	//        (blocking symlinks placed at sensitive daemon paths pointing into brainDir).
	//      - fs_write: HARD VerdictDeny in ALL access modes (ask, auto, full,
	//        including Home $HOME sessions and explicit allow rules).
	//      - fs_read: NEVER auto-approve (even in auto, full, or Home) and
	//        NEVER eligible for saved allow rules; always VerdictAsk unless
	//        explicitly denied.
	if !inBrainExempt && (IsSensitiveDaemonPath(resolvedPath) || (rawPath != "" && IsSensitiveDaemonPath(rawPath))) {
		if forWrite {
			return PolicyEvaluation{
				Verdict:         VerdictDeny,
				sensitiveDaemon: true,
				Meta: ToolApprovalMeta{
					Capability: capKind,
					Target:     resolvedPath,
					Reason:     fmt.Sprintf("Protected daemon path: modifying %q is not allowed", nonEmpty(rawPath, resolvedPath)),
				},
			}
		}
		if eff, r := MatchRules(rules, "fs_read", resolvedPath, workspace); eff == "deny" {
			return PolicyEvaluation{
				Verdict:         VerdictDeny,
				sensitiveDaemon: true,
				Meta: ToolApprovalMeta{
					Capability: "fs_read",
					Target:     resolvedPath,
					Reason:     fmt.Sprintf("Permission denied by rule %q", r.Pattern),
				},
			}
		}
		switch NormalizeGuardPolicy(opts.SensitiveDaemonReadPolicy) {
		case "deny":
			return PolicyEvaluation{
				Verdict:         VerdictDeny,
				sensitiveDaemon: true,
				Meta: ToolApprovalMeta{
					Capability:           "fs_read",
					Target:               nonEmpty(rawPath, resolvedPath),
					Reason:               fmt.Sprintf("Reading protected daemon path %q is denied by host security settings", nonEmpty(rawPath, resolvedPath)),
					GuardKind:            GuardKindSensitiveDaemonRead,
					SensitiveDaemonGuard: true,
				},
			}
		case "allow":
			// Host setting disables the extra sensitive-daemon read guard; fall
			// through to step 2+ so explicit fs_read rules and normal ask/auto/full
			// workspace sandbox semantics still apply.
		default:
			return PolicyEvaluation{
				Verdict:         VerdictAsk,
				sensitiveDaemon: true,
				Meta: ToolApprovalMeta{
					Capability:           "fs_read",
					Target:               nonEmpty(rawPath, resolvedPath),
					Reason:               fmt.Sprintf("Reading protected daemon path %q requires explicit one-time confirmation", nonEmpty(rawPath, resolvedPath)),
					Risk:                 "high",
					AccessMode:           accessMode,
					GuardKind:            GuardKindSensitiveDaemonRead,
					SensitiveDaemonGuard: true,
					ProposedRule:         nil,
					CanAllowSession:      false,
					CanAllowAlways:       false,
					CallGrants:           []PermissionRule{{Effect: "allow", Kind: "fs_read", Pattern: filepath.ToSlash(resolvedPath)}},
				},
			}
		}
	}

	// 1. ProjectReadOnly hard block on workspace writes (brainDir stays writable).
	if forWrite && projectReadOnly && !inBrain {
		return PolicyEvaluation{
			Verdict: VerdictDeny,
			Meta: ToolApprovalMeta{
				Capability: capKind,
				Target:     resolvedPath,
				Reason:     fmt.Sprintf("Read-only mode: modifying %q is not allowed in this mode", nonEmpty(rawPath, resolvedPath)),
			},
		}
	}

	protected, protReason := IsProtectedWorkspacePath(workspace, resolvedPath, forWrite)
	isProtInWs := inWorkspace && protected

	// 2. Explicit Deny / Ask / Allow rules (fs_write grant also satisfies fs_read on the same path).
	explicitAsk := false
	explicitAskPattern := ""
	if eff, r := MatchRules(rules, capKind, resolvedPath, workspace); eff == "deny" {
		return PolicyEvaluation{
			Verdict: VerdictDeny,
			Meta: ToolApprovalMeta{
				Capability: capKind,
				Target:     resolvedPath,
				Reason:     fmt.Sprintf("Permission denied by rule %q", r.Pattern),
			},
		}
	} else if eff == "ask" {
		explicitAsk = true
		explicitAskPattern = r.Pattern
	} else if eff == "allow" && allowsPathByRule(rules, capKind, resolvedPath, workspace, isProtInWs) {
		callRule := PermissionRule{Effect: "allow", Kind: capKind, Pattern: filepath.ToSlash(resolvedPath)}
		return PolicyEvaluation{
			Verdict: VerdictAllow,
			Meta:    ToolApprovalMeta{CallGrants: []PermissionRule{callRule}},
		}
	}
	if !forWrite && !explicitAsk {
		if eff, _ := MatchRules(rules, "fs_write", resolvedPath, workspace); eff == "allow" && allowsPathByRule(rules, "fs_write", resolvedPath, workspace, isProtInWs) {
			callRule := PermissionRule{Effect: "allow", Kind: "fs_read", Pattern: filepath.ToSlash(resolvedPath)}
			return PolicyEvaluation{
				Verdict: VerdictAllow,
				Meta:    ToolApprovalMeta{CallGrants: []PermissionRule{callRule}},
			}
		}
	}
	if toolName != "" && !explicitAsk {
		if eff, _ := MatchRules(rules, "tool", toolName, workspace); eff == "allow" && (inWorkspace || inBrain) {
			if !protected {
				return PolicyEvaluation{Verdict: VerdictAllow}
			}
		}
	}

	if explicitAsk {
		prop, ok := ProposePathRule(capKind, resolvedPath, workspace, isProtInWs)
		callGrant := PermissionRule{Effect: "allow", Kind: capKind, Pattern: filepath.ToSlash(resolvedPath)}
		return PolicyEvaluation{
			Verdict:         VerdictAsk,
			explicitRuleAsk: true,
			Meta: ToolApprovalMeta{
				Capability:      capKind,
				Target:          nonEmpty(rawPath, resolvedPath),
				Reason:          fmt.Sprintf("Permission rule %q requires confirmation", explicitAskPattern),
				Risk:            "medium",
				AccessMode:      accessMode,
				ProposedRule:    prop,
				CanAllowSession: ok,
				CanAllowAlways:  ok,
				CallGrants:      []PermissionRule{callGrant},
			},
		}
	}

	// 3. Full access mode allows everything not explicitly denied/asked above.
	if accessMode == "full" {
		return PolicyEvaluation{Verdict: VerdictAllow}
	}

	// 4. Brain scratch directory is always allowed in auto mode (and read-only in ask? In ask mode, tools prompt unless allowed).
	if inBrain && accessMode == "auto" {
		return PolicyEvaluation{Verdict: VerdictAllow}
	}

	// 5. Protected paths inside workspace ALWAYS prompt in both "auto" and "ask".
	if isProtInWs {
		prop, ok := ProposePathRule(capKind, resolvedPath, workspace, true)
		callGrant := PermissionRule{Effect: "allow", Kind: capKind, Pattern: filepath.ToSlash(resolvedPath)}
		return PolicyEvaluation{
			Verdict: VerdictAsk,
			Meta: ToolApprovalMeta{
				Capability:      capKind,
				Target:          nonEmpty(rawPath, resolvedPath),
				Reason:          protReason,
				Risk:            "high",
				AccessMode:      accessMode,
				ProposedRule:    prop,
				CanAllowSession: ok,
				CanAllowAlways:  ok,
				CallGrants:      []PermissionRule{callGrant},
			},
		}
	}

	// 6. Outside workspace & outside brainDir ALWAYS prompts in both "auto" and "ask".
	if !inWorkspace && !inBrain {
		prop, ok := ProposePathRule(capKind, resolvedPath, workspace, false)
		risk := "medium"
		if forWrite || !ok {
			risk = "high"
		}
		verb := "Read file outside workspace"
		if forWrite {
			verb = "Write file outside workspace"
		}
		callGrant := PermissionRule{Effect: "allow", Kind: capKind, Pattern: filepath.ToSlash(resolvedPath)}
		return PolicyEvaluation{
			Verdict: VerdictAsk,
			Meta: ToolApprovalMeta{
				Capability:      capKind,
				Target:          resolvedPath,
				Reason:          verb,
				Risk:            risk,
				AccessMode:      accessMode,
				ProposedRule:    prop,
				CanAllowSession: ok,
				CanAllowAlways:  ok,
				CallGrants:      []PermissionRule{callGrant},
			},
		}
	}

	// 7. Inside workspace (or brainDir), non-protected:
	//    - "auto" allows both reads and writes immediately.
	//    - "ask" prompts on pre-tool calls (`toolName != ""`) unless covered by a
	//      permission rule above, while allowing mid-execution workspace reads (`toolName == ""`)
	//      inside an already-approved command.
	if accessMode == "auto" || (!forWrite && accessMode == "ask" && toolName == "") {
		return PolicyEvaluation{Verdict: VerdictAllow}
	}

	var prop *PermissionRule
	if workspace != "" {
		wsCanon, err := canonicalOrParent(workspace)
		if err != nil {
			wsCanon = filepath.Clean(workspace)
		}
		wsGlob := strings.TrimRight(filepath.ToSlash(wsCanon), "/") + "/**"
		label := "Allow reading workspace files"
		if forWrite {
			label = "Allow writing workspace files"
		}
		prop = &PermissionRule{
			ID:      NewRuleID(),
			Effect:  "allow",
			Kind:    capKind,
			Pattern: wsGlob,
			Label:   label,
		}
	}
	verb := "reading"
	if forWrite {
		verb = "modifying"
	}
	callGrant := PermissionRule{Effect: "allow", Kind: capKind, Pattern: filepath.ToSlash(resolvedPath)}
	return PolicyEvaluation{
		Verdict: VerdictAsk,
		Meta: ToolApprovalMeta{
			Capability:      capKind,
			Target:          nonEmpty(rawPath, resolvedPath),
			Reason:          fmt.Sprintf("Ask for approval mode requires confirmation before %s this file", verb),
			Risk:            "low",
			AccessMode:      "ask",
			ProposedRule:    prop,
			CanAllowSession: prop != nil,
			CanAllowAlways:  prop != nil,
			CallGrants:      []PermissionRule{callGrant},
		},
	}
}

func evaluateFetchURLCheck(rawURL, accessMode, workspace string, rules []PermissionRule, blockedLoopbackPorts []int) PolicyEvaluation {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		if accessMode == "full" || accessMode == "auto" {
			return PolicyEvaluation{Verdict: VerdictAllow}
		}
	}
	rawHost := ""
	if u != nil {
		rawHost = u.Hostname()
	}
	host := normalizeHostForSSRF(rawHost)

	// 1. Cloud instance metadata endpoints are ALWAYS hard-blocked in every mode (including "full").
	if rawHost != "" && isCloudMetadataHost(rawHost) {
		return PolicyEvaluation{
			Verdict: VerdictDeny,
			Meta: ToolApprovalMeta{
				Capability: "net",
				Target:     nonEmpty(u.Host, rawHost),
				Reason:     fmt.Sprintf("Cloud metadata endpoint %q is blocked", rawHost),
			},
		}
	}

	// 1.5. Blocked loopback ports (runner control port / local daemon admin IPC port)
	// are ALWAYS hard-blocked in every mode (including "auto" and "full").
	if rawHost != "" && len(blockedLoopbackPorts) > 0 && isLoopbackOrUnspecifiedHostForPortBlock(rawHost) {
		if pNum, perr := strconv.Atoi(urlEffectivePort(u)); perr == nil && pNum > 0 {
			for _, bp := range blockedLoopbackPorts {
				if bp > 0 && bp == pNum {
					return PolicyEvaluation{
						Verdict: VerdictDeny,
						Meta: ToolApprovalMeta{
							Capability: "net",
							Target:     nonEmpty(u.Host, rawHost),
							Reason:     fmt.Sprintf("Loopback port %d is restricted", pNum),
						},
					}
				}
			}
		}
	}

	// 2. Explicit Deny rules always win before any Allow rule or mode check.
	if rawHost != "" {
		port := urlEffectivePort(u)
		if eff, r := matchNetRulesHostPort(rules, rawHost, port, workspace); eff == "deny" {
			return PolicyEvaluation{
				Verdict: VerdictDeny,
				Meta: ToolApprovalMeta{
					Capability: "net",
					Target:     nonEmpty(u.Host, rawHost),
					Reason:     fmt.Sprintf("Network access to %q blocked by rule %q", nonEmpty(u.Host, rawHost), r.Pattern),
				},
			}
		}
	}

	// 3. In jailed modes ("auto" and "ask"), hard-deny ambiguous *.localhost subdomains
	// and private/link-local/unspecified/CGNAT literal IP targets against SSRF.
	if accessMode != "full" && rawHost != "" {
		if strings.HasSuffix(host, ".localhost") {
			return PolicyEvaluation{
				Verdict: VerdictDeny,
				Meta: ToolApprovalMeta{
					Capability: "net",
					Target:     nonEmpty(u.Host, rawHost),
					Reason:     fmt.Sprintf("Localhost subdomain %q is blocked for security", rawHost),
				},
			}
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
				}
			}
			if !addr.IsLoopback() && isPrivateOrReservedAddr(addr) {
				return PolicyEvaluation{
					Verdict: VerdictDeny,
					Meta: ToolApprovalMeta{
						Capability: "net",
						Target:     nonEmpty(u.Host, rawHost),
						Reason:     fmt.Sprintf("Private or reserved IP address %q is blocked", rawHost),
					},
				}
			}
		}
	}

	// 4. Explicit Ask / Allow rules.
	explicitNetAsk := false
	if rawHost != "" {
		port := urlEffectivePort(u)
		if eff, _ := matchNetRulesHostPort(rules, rawHost, port, workspace); eff == "ask" {
			explicitNetAsk = true
		} else if eff == "allow" {
			grantPat := host
			if isLoopbackHost(rawHost) && port != "" {
				grantPat = net.JoinHostPort(host, port)
			}
			return PolicyEvaluation{
				Verdict: VerdictAllow,
				Meta: ToolApprovalMeta{
					CallGrants: []PermissionRule{{Effect: "allow", Kind: "net", Pattern: grantPat}},
				},
			}
		}
	}

	if !explicitNetAsk && accessMode == "full" {
		return PolicyEvaluation{Verdict: VerdictAllow}
	}
	if !explicitNetAsk && rawHost != "" && isLoopbackHost(rawHost) && accessMode == "auto" {
		return PolicyEvaluation{Verdict: VerdictAllow}
	}
	target := rawURL
	if host != "" {
		target = host
	}
	prop, ok := ProposeNetRule(rawHost)
	var callGrants []PermissionRule
	if host != "" {
		callGrants = []PermissionRule{{Effect: "allow", Kind: "net", Pattern: host}}
	}
	return PolicyEvaluation{
		Verdict: VerdictAsk,
		Meta: ToolApprovalMeta{
			Capability:      "net",
			Target:          target,
			Reason:          "Outbound network request requires approval",
			Risk:            "medium",
			AccessMode:      accessMode,
			ProposedRule:    prop,
			CanAllowSession: ok,
			CanAllowAlways:  ok,
			CallGrants:      callGrants,
		},
	}
}

func humanToolName(canonical string) string {
	switch canonical {
	case "run_code":
		return "JavaScript"
	case "web_search":
		return "Web search"
	case "fetch_url":
		return "Fetch URL"
	case "bg_cancel":
		return "Cancel background task"
	case "bg_await":
		return "Wait for background task"
	case "bg_check":
		return "Check background task"
	case "session_history":
		return "Session history"
	case "widget_set":
		return "Save widget"
	case "widget_list":
		return "List widgets"
	case "widget_lint":
		return "Lint widget"
	case "widget_read":
		return "Read widget"
	case "widget_edit":
		return "Edit widget"
	case "call_mcp_tool":
		return "MCP tool"
	case "list_resources":
		return "List MCP resources"
	case "read_resource":
		return "Read MCP resource"
	case "mcp_tool_schema":
		return "Inspect MCP tool schema"
	case "inspect_images":
		return "Inspect images"
	default:
		return canonical
	}
}

type inspectPolicyTarget struct {
	resolved   string
	raw        string
	isWildcard bool
}

func splitImageGlobPattern(cwd, rawGlob string) (baseDir, rawBase, relPattern string, hasWildcard bool) {
	trimmed := strings.TrimSpace(rawGlob)
	norm := normalizePlatformPath(trimmed)
	slashed := strings.ReplaceAll(norm, `\`, `/`)
	wi := strings.IndexAny(slashed, "*?[{")
	if wi < 0 {
		return resolvePathForPolicy(cwd, norm), trimmed, "", false
	}
	prefix := slashed[:wi]
	slashIdx := strings.LastIndexByte(prefix, '/')
	if slashIdx < 0 {
		return resolvePath(cwd, "."), "", slashed, true
	}
	if slashIdx == 0 {
		return filepath.FromSlash("/"), "/", slashed[1:], true
	}
	if slashIdx == 2 && len(slashed) >= 3 && slashed[1] == ':' {
		rawBase = slashed[:3]
		return filepath.FromSlash(rawBase), rawBase, slashed[3:], true
	}
	rawBase = slashed[:slashIdx]
	return resolvePathForPolicy(cwd, filepath.FromSlash(rawBase)), rawBase, slashed[slashIdx+1:], true
}

func policyRiskRank(ev PolicyEvaluation) int {
	if ev.sensitiveDaemon {
		return 4
	}
	switch strings.ToLower(strings.TrimSpace(ev.Meta.Risk)) {
	case "high":
		return 3
	case "medium":
		return 2
	case "low":
		return 1
	default:
		return 0
	}
}

func evaluateInspectImagesCall(
	argMap map[string]any,
	toolRuleEff string,
	toolRuleMatch PermissionRule,
	accessMode string,
	workspace string,
	brainDir string,
	projectReadOnly bool,
	rules []PermissionRule,
	opts ToolPolicyOptions,
) PolicyEvaluation {
	var targets []inspectPolicyTarget
	if rawPaths, ok := argMap["paths"].([]any); ok {
		for _, elem := range rawPaths {
			if s, ok := elem.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					targets = append(targets, inspectPolicyTarget{
						resolved: resolvePathForPolicy(workspace, trimmed),
						raw:      trimmed,
					})
				}
			}
		}
	} else if s, ok := argMap["paths"].(string); ok {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			targets = append(targets, inspectPolicyTarget{
				resolved: resolvePathForPolicy(workspace, trimmed),
				raw:      trimmed,
			})
		}
	}

	var globExtraAsk *PolicyEvaluation
	if rawGlob, ok := argMap["glob"].(string); ok {
		rawGlob = strings.TrimSpace(rawGlob)
		if rawGlob != "" {
			baseDir, rawBase, relPat, hasWild := splitImageGlobPattern(workspace, rawGlob)
			if !hasWild {
				targets = append(targets, inspectPolicyTarget{
					resolved: baseDir,
					raw:      rawGlob,
				})
			} else {
				targets = append(targets, inspectPolicyTarget{
					resolved:   baseDir,
					raw:        nonEmpty(rawBase, rawGlob),
					isWildcard: true,
				})
				// Check the wildcard suffix (relPat) only so exempt daemon subtrees
				// (pdf_cache, brainDir, swarmScratch) already cleared via baseDir
				// never false-positive, while patterns like "**/.indirect-code/*.png"
				// or "**/.git/hooks/*" are still caught pre-tool.
				relProbe := "/" + strings.TrimLeft(strings.ReplaceAll(relPat, `\`, `/`), "/")
				handledSensitiveGlob := false
				if isSensitiveDaemonPathLexical(relProbe, nil) {
					switch NormalizeGuardPolicy(opts.SensitiveDaemonReadPolicy) {
					case "deny":
						return PolicyEvaluation{
							Verdict:         VerdictDeny,
							sensitiveDaemon: true,
							Meta: ToolApprovalMeta{
								Capability:           "fs_read",
								Target:               rawGlob,
								Reason:               fmt.Sprintf("Reading protected daemon path pattern %q is denied by host security settings", rawGlob),
								GuardKind:            GuardKindSensitiveDaemonRead,
								SensitiveDaemonGuard: true,
							},
						}
					case "allow":
						// Extra sensitive-daemon read guard disabled by host setting; fall through.
					default:
						handledSensitiveGlob = true
						ev := PolicyEvaluation{
							Verdict:         VerdictAsk,
							sensitiveDaemon: true,
							Meta: ToolApprovalMeta{
								Capability:           "fs_read",
								Target:               rawGlob,
								Reason:               fmt.Sprintf("Reading protected daemon path pattern %q requires explicit one-time confirmation", rawGlob),
								Risk:                 "high",
								AccessMode:           accessMode,
								GuardKind:            GuardKindSensitiveDaemonRead,
								SensitiveDaemonGuard: true,
								ProposedRule:         nil,
								CanAllowSession:      false,
								CanAllowAlways:       false,
							},
						}
						globExtraAsk = &ev
					}
				}
				if !handledSensitiveGlob && accessMode != "full" {
					if prot, reason := checkProtectedSlashPath(path.Clean(relProbe), false); prot {
						ev := PolicyEvaluation{
							Verdict: VerdictAsk,
							Meta: ToolApprovalMeta{
								Capability:      "fs_read",
								Target:          rawGlob,
								Reason:          reason,
								Risk:            "high",
								AccessMode:      accessMode,
								ProposedRule:    nil,
								CanAllowSession: false,
								CanAllowAlways:  false,
							},
						}
						globExtraAsk = &ev
					}
				}
			}
		}
	}

	if len(targets) == 0 {
		targets = append(targets, inspectPolicyTarget{resolved: workspace, raw: ""})
	}

	var bestAsk *PolicyEvaluation
	anyNonPersistableAsk := false
	var allCallGrants []PermissionRule
	appendGrant := func(g PermissionRule) {
		if strings.TrimSpace(g.Pattern) == "" {
			return
		}
		allCallGrants = append(allCallGrants, g)
	}

	for _, tgt := range targets {
		ev := EvaluateFSCheckWithOptions("fs_read", "inspect_images", tgt.resolved, tgt.raw, accessMode, workspace, brainDir, projectReadOnly, rules, opts)
		if ev.Verdict == VerdictDeny {
			return ev
		}
		for _, g := range ev.Meta.CallGrants {
			appendGrant(g)
		}
		if tgt.isWildcard && !ev.sensitiveDaemon && ev.Verdict == VerdictAsk {
			baseCanon, err := canonicalOrParent(tgt.resolved)
			if err != nil {
				baseCanon = filepath.Clean(tgt.resolved)
			}
			appendGrant(PermissionRule{
				Effect:  "allow",
				Kind:    "fs_read",
				Pattern: strings.TrimRight(filepath.ToSlash(baseCanon), "/") + "/**",
			})
		}
		if ev.Verdict == VerdictAsk {
			if ev.sensitiveDaemon || !ev.Meta.CanAllowSession || !ev.Meta.CanAllowAlways {
				anyNonPersistableAsk = true
			}
			if bestAsk == nil || policyRiskRank(ev) > policyRiskRank(*bestAsk) {
				cp := ev
				bestAsk = &cp
			}
		}
	}

	if globExtraAsk != nil {
		if globExtraAsk.sensitiveDaemon || !globExtraAsk.Meta.CanAllowSession || !globExtraAsk.Meta.CanAllowAlways {
			anyNonPersistableAsk = true
		}
		if bestAsk == nil || policyRiskRank(*globExtraAsk) > policyRiskRank(*bestAsk) {
			cp := *globExtraAsk
			bestAsk = &cp
		}
	}

	if bestAsk != nil {
		if anyNonPersistableAsk {
			bestAsk.Meta.CanAllowSession = false
			bestAsk.Meta.CanAllowAlways = false
			bestAsk.Meta.ProposedRule = nil
		}
		if len(allCallGrants) > 0 {
			bestAsk.Meta.CallGrants = NormalizePermissionRules(allCallGrants)
		}
		return *bestAsk
	}

	if toolRuleEff == "ask" {
		prop := &PermissionRule{
			ID:      NewRuleID(),
			Effect:  "allow",
			Kind:    "tool",
			Pattern: "inspect_images",
			Label:   "Allow Inspect images",
		}
		return PolicyEvaluation{
			Verdict: VerdictAsk,
			Meta: ToolApprovalMeta{
				Capability:      "tool",
				Target:          "inspect_images",
				Reason:          fmt.Sprintf("Permission rule %q requires confirmation before running Inspect images", toolRuleMatch.Pattern),
				Risk:            "low",
				AccessMode:      accessMode,
				ProposedRule:    prop,
				CanAllowSession: true,
				CanAllowAlways:  true,
				CallGrants:      NormalizePermissionRules(allCallGrants),
			},
		}
	}

	return PolicyEvaluation{
		Verdict: VerdictAllow,
		Meta: ToolApprovalMeta{
			CallGrants: NormalizePermissionRules(allCallGrants),
		},
	}
}

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
