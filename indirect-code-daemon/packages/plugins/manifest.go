package plugins

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
)

// ValidationSeverity classifies a plugin/MCP validation finding.
type ValidationSeverity string

const (
	SeverityError   ValidationSeverity = "error"
	SeverityWarning ValidationSeverity = "warning"
	SeverityNote    ValidationSeverity = "note"
)

// ValidationFinding is one structured diagnostic emitted by manifest/config/component validation.
type ValidationFinding struct {
	Severity ValidationSeverity `json:"severity"`
	Code     string             `json:"code"`
	File     string             `json:"file,omitempty"`
	Message  string             `json:"message"`
}

// Author represents plugin author metadata, decoded from either a plain string
// or an object {"name", "email"?, "url"?}.
type Author struct {
	Name  string `json:"name"`
	Email string `json:"email,omitempty"`
	URL   string `json:"url,omitempty"`
}

// Repository represents plugin repository metadata, decoded from either a URL
// string or an object {"type", "url"}.
type Repository struct {
	Type string `json:"type,omitempty"`
	URL  string `json:"url"`
}

// Manifest is Indirect Code's native plugin.json schema.
type Manifest struct {
	Schema           string      `json:"$schema,omitempty"`
	Name             string      `json:"name"`
	DisplayName      string      `json:"displayName,omitempty"`
	Description      string      `json:"description,omitempty"`
	Version          string      `json:"version,omitempty"`
	Disabled         bool        `json:"disabled,omitempty"`
	Logo             string      `json:"logo,omitempty"`
	SuggestedPrompts []string    `json:"suggestedPrompts,omitempty"`
	Author           *Author     `json:"author,omitempty"`
	Homepage         string      `json:"homepage,omitempty"`
	Repository       *Repository `json:"repository,omitempty"`
	License          string      `json:"license,omitempty"`
	Keywords         []string    `json:"keywords,omitempty"`
}

// MCPConfig is Indirect Code's native mcp_config.json schema (used both for
// plugin-bundled MCP servers and standalone global/workspace mcp_config.json).
type MCPConfig struct {
	MCPServers map[string]MCPServerConfig `json:"mcpServers"`
}

// MCPServerConfig defines a single stdio or Streamable HTTP MCP server.
type MCPServerConfig struct {
	Command         string                   `json:"command,omitempty"`
	Args            []string                 `json:"args,omitempty"`
	Env             map[string]string        `json:"env,omitempty"`
	Cwd             string                   `json:"cwd,omitempty"`
	ServerURL       string                   `json:"serverUrl,omitempty"`
	URL             string                   `json:"url,omitempty"`
	Headers         map[string]string        `json:"headers,omitempty"`
	OAuth           *MCPOAuthConfig          `json:"oauth,omitempty"`
	Variables       []MCPVariable            `json:"variables,omitempty"`
	Disabled        bool                     `json:"disabled,omitempty"`
	DefaultEager    bool                     `json:"defaultEager,omitempty"`
	EnabledTools    []string                 `json:"enabledTools,omitempty"`
	DisabledTools   []string                 `json:"disabledTools,omitempty"`
	Tools           map[string]MCPToolConfig `json:"tools,omitempty"`
	TimeoutSeconds  int                      `json:"timeoutSeconds,omitempty"`
	AllowLoopback   bool                     `json:"allowLoopback,omitempty"`
	AllowPrivateLAN bool                     `json:"allowPrivateLAN,omitempty"`
}

// EffectiveURL returns the configured remote MCP Streamable HTTP endpoint.
func (c MCPServerConfig) EffectiveURL() string {
	if s := strings.TrimSpace(c.ServerURL); s != "" {
		return s
	}
	return strings.TrimSpace(c.URL)
}

// Transport returns "stdio", "streamable-http", or "" when neither/invalid.
func (c MCPServerConfig) Transport() string {
	hasCmd := strings.TrimSpace(c.Command) != ""
	hasURL := c.EffectiveURL() != ""
	if hasCmd && !hasURL {
		return "stdio"
	}
	if hasURL && !hasCmd {
		return "streamable-http"
	}
	return ""
}

// MCPOAuthConfig holds optional manual OAuth client configuration.
type MCPOAuthConfig struct {
	ClientID     string   `json:"clientId,omitempty"`
	ClientSecret string   `json:"clientSecret,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
}

// MCPVariable declares a user-supplied secret/configuration variable referenced
// as ${NAME} inside a server's mcp_config.json fields.
type MCPVariable struct {
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Link        string `json:"link,omitempty"`
	Secret      *bool  `json:"secret,omitempty"`
}

// IsSecret reports whether the variable should be masked as a secret (default true).
func (v MCPVariable) IsSecret() bool {
	return v.Secret == nil || *v.Secret
}

// MCPToolConfig defines per-tool loading/execution overrides.
type MCPToolConfig struct {
	Eager      *bool  `json:"eager,omitempty"`
	Background string `json:"background,omitempty"` // "" | "off" | "always"
}

// IsEager resolves the effective eager setting for a tool given the server's
// DefaultEager policy, honoring explicit per-tool overrides (including false).
func (c MCPToolConfig) IsEager(defaultEager bool) bool {
	if c.Eager != nil {
		return *c.Eager
	}
	return defaultEager
}

// HooksSummary holds Phase 1 validation metadata and SHA-256 hash-pinning for
// native hooks.json without executing hook commands yet (Phase 2 runtime).
type HooksSummary struct {
	Groups       int               `json:"groups"`
	HandlerCount int               `json:"handlerCount"`
	Events       map[string]int    `json:"events,omitempty"`
	SHA256       string            `json:"sha256"`
	GroupNames   []string          `json:"groupNames,omitempty"`
	Disabled     map[string]bool   `json:"disabled,omitempty"`
}

// PluginVariableRef ties a declared MCP variable back to its owning server key.
type PluginVariableRef struct {
	ServerKey   string `json:"serverKey"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Link        string `json:"link,omitempty"`
	Secret      bool   `json:"secret"`
}

// Plugin is one discovered and parsed Indirect Code plugin.
type Plugin struct {
	Dir        string              `json:"dir"`
	RootDir    string              `json:"rootDir"`
	Scope      string              `json:"scope"` // "builtin" | "global" | "workspace"
	IsBuiltin  bool                `json:"isBuiltin"`
	Manifest   Manifest            `json:"manifest"`
	MCPConfig  *MCPConfig          `json:"mcpConfig,omitempty"`
	SkillFiles []string            `json:"skillFiles,omitempty"`
	RuleFiles  []string            `json:"ruleFiles,omitempty"`
	Hooks      *HooksSummary       `json:"hooks,omitempty"`
	HasReadme  bool                `json:"hasReadme"`
	ReadmePath string              `json:"readmePath,omitempty"`
	HasLogo    bool                `json:"hasLogo"`
	LogoPath   string              `json:"logoPath,omitempty"`
	LogoHash   string              `json:"logoHash,omitempty"`
	Digest     string              `json:"digest,omitempty"`
	Findings   []ValidationFinding `json:"findings,omitempty"`
}

// EffectiveName returns the plugin's logical name, falling back to its install dir.
func (p *Plugin) EffectiveName() string {
	if p == nil {
		return ""
	}
	if n := strings.TrimSpace(p.Manifest.Name); n != "" {
		return n
	}
	return p.Dir
}

// EffectiveDisplayName returns displayName when set, falling back to EffectiveName.
func (p *Plugin) EffectiveDisplayName() string {
	if p == nil {
		return ""
	}
	if d := strings.TrimSpace(p.Manifest.DisplayName); d != "" {
		return d
	}
	return p.EffectiveName()
}

// HasErrors reports whether any validation finding has severity "error".
func (p *Plugin) HasErrors() bool {
	if p == nil {
		return false
	}
	return HasErrorFindings(p.Findings)
}

// HasExecutableComponents reports whether the plugin contains MCP servers,
// hooks, or JS skills that execute code or alter tool policies (subject to
// Workspace Trust in workspace scope).
func (p *Plugin) HasExecutableComponents() bool {
	if p == nil {
		return false
	}
	if p.MCPConfig != nil && len(p.MCPConfig.MCPServers) > 0 {
		return true
	}
	if p.Hooks != nil && p.Hooks.HandlerCount > 0 {
		return true
	}
	if len(p.SkillFiles) > 0 {
		return true
	}
	return false
}

// RequiredVariables returns all MCP variables declared across the plugin's
// enabled (non-disabled) MCP servers, sorted deterministically.
func (p *Plugin) RequiredVariables() []PluginVariableRef {
	if p == nil || p.MCPConfig == nil || len(p.MCPConfig.MCPServers) == 0 {
		return nil
	}
	keys := make([]string, 0, len(p.MCPConfig.MCPServers))
	for k := range p.MCPConfig.MCPServers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []PluginVariableRef
	for _, k := range keys {
		srv := p.MCPConfig.MCPServers[k]
		if srv.Disabled {
			continue
		}
		for _, v := range srv.Variables {
			out = append(out, PluginVariableRef{
				ServerKey:   k,
				Name:        v.Name,
				Title:       v.Title,
				Description: v.Description,
				Link:        v.Link,
				Secret:      v.IsSecret(),
			})
		}
	}
	return out
}

// HasErrorFindings reports whether findings contains at least one error.
func HasErrorFindings(findings []ValidationFinding) bool {
	for _, f := range findings {
		if f.Severity == SeverityError {
			return true
		}
	}
	return false
}

var (
	kebabNameRe    = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	varNameRe      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	varRefRe       = regexp.MustCompile(`\$\{([A-Za-z0-9_]+)\}`)
	semverLooseRe  = regexp.MustCompile(`^v?\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
	installDirRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	serverKeyRe    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
)

// IsValidPluginName reports whether name is valid kebab-case (1..64 chars).
func IsValidPluginName(name string) bool {
	return len(name) >= 1 && len(name) <= 64 && kebabNameRe.MatchString(name)
}

// IsValidInstallDir reports whether dir is a safe plugin install directory ID.
func IsValidInstallDir(dir string) bool {
	if dir == "" || dir == "." || dir == ".." {
		return false
	}
	if strings.HasPrefix(dir, ".") || strings.ContainsAny(dir, `/\:`) {
		return false
	}
	return installDirRe.MatchString(dir)
}

// ParseManifest strictly parses Indirect Code's native plugin.json (JSONC).
// Unknown top-level keys emit Warnings without blocking load; any known key
// with the wrong JSON type emits an Error and causes load failure.
func ParseManifest(raw []byte, fallbackDir string, strict bool) (Manifest, []ValidationFinding) {
	var findings []ValidationFinding
	addErr := func(code, msg string) {
		findings = append(findings, ValidationFinding{
			Severity: SeverityError, Code: code, File: "plugin.json", Message: msg,
		})
	}
	addWarn := func(code, msg string) {
		findings = append(findings, ValidationFinding{
			Severity: SeverityWarning, Code: code, File: "plugin.json", Message: msg,
		})
	}

	stripped, err := StripJSONC(raw)
	if err != nil {
		addErr("invalid_jsonc", err.Error())
		return Manifest{}, findings
	}
	if len(bytes.TrimSpace(stripped)) == 0 {
		addErr("invalid_json", "plugin.json is empty")
		return Manifest{}, findings
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(stripped, &top); err != nil {
		addErr("invalid_json", fmt.Sprintf("plugin.json is not a valid JSON object: %v", err))
		return Manifest{}, findings
	}
	if top == nil {
		addErr("invalid_json", "plugin.json must be a JSON object, got null")
		return Manifest{}, findings
	}

	known := map[string]bool{
		"$schema": true, "name": true, "displayName": true, "description": true,
		"version": true, "disabled": true, "logo": true, "suggestedPrompts": true,
		"author": true, "homepage": true, "repository": true, "license": true,
		"keywords": true,
	}

	keys := make([]string, 0, len(top))
	for k := range top {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !known[k] {
			addWarn("unknown_key", fmt.Sprintf("unknown field %q in plugin.json will be ignored", k))
		}
	}

	var m Manifest
	decodeStrictString := func(key string) (string, bool) {
		val, ok := top[key]
		if !ok {
			return "", false
		}
		var s string
		if err := strictUnmarshal(val, &s); err != nil {
			addErr("invalid_type", fmt.Sprintf("field %q must be a string", key))
			return "", false
		}
		return s, true
	}

	if s, ok := decodeStrictString("$schema"); ok {
		m.Schema = strings.TrimSpace(s)
	}
	if s, ok := decodeStrictString("name"); ok {
		m.Name = strings.TrimSpace(s)
	}
	if s, ok := decodeStrictString("displayName"); ok {
		m.DisplayName = strings.TrimSpace(s)
	}
	if s, ok := decodeStrictString("description"); ok {
		m.Description = strings.TrimSpace(s)
	}
	if s, ok := decodeStrictString("version"); ok {
		m.Version = strings.TrimSpace(s)
		if m.Version != "" && !semverLooseRe.MatchString(m.Version) {
			if strict {
				addErr("invalid_version", fmt.Sprintf("version %q is not valid SemVer (expected MAJOR.MINOR.PATCH)", m.Version))
			} else {
				addWarn("invalid_version", fmt.Sprintf("version %q is not standard SemVer", m.Version))
			}
		}
	}
	if val, ok := top["disabled"]; ok {
		var b bool
		if err := strictUnmarshal(val, &b); err != nil {
			addErr("invalid_type", `field "disabled" must be a boolean`)
		} else {
			m.Disabled = b
		}
	}
	if s, ok := decodeStrictString("logo"); ok {
		logo := strings.TrimSpace(s)
		if logo != "" {
			if err := validateRelativeLogoPath(logo); err != nil {
				addWarn("invalid_logo", err.Error())
			} else {
				m.Logo = logo
			}
		}
	}
	if val, ok := top["suggestedPrompts"]; ok {
		list, err := decodeStrictStringSlice(val)
		if err != nil {
			addErr("invalid_type", `field "suggestedPrompts" must be an array of strings`)
		} else {
			var filtered []string
			for _, item := range list {
				if t := strings.TrimSpace(item); t != "" {
					filtered = append(filtered, t)
				}
			}
			if len(filtered) > 3 {
				addWarn("too_many_suggested_prompts", fmt.Sprintf("suggestedPrompts has %d entries; only the first 3 are kept", len(filtered)))
				filtered = filtered[:3]
			}
			m.SuggestedPrompts = filtered
		}
	}
	if val, ok := top["author"]; ok {
		author, err := decodeStrictAuthor(val)
		if err != nil {
			addErr("invalid_type", fmt.Sprintf(`field "author": %v`, err))
		} else {
			m.Author = author
		}
	}
	if s, ok := decodeStrictString("homepage"); ok {
		m.Homepage = strings.TrimSpace(s)
	}
	if val, ok := top["repository"]; ok {
		repo, err := decodeStrictRepository(val)
		if err != nil {
			addErr("invalid_type", fmt.Sprintf(`field "repository": %v`, err))
		} else {
			m.Repository = repo
		}
	}
	if s, ok := decodeStrictString("license"); ok {
		m.License = strings.TrimSpace(s)
	}
	if val, ok := top["keywords"]; ok {
		list, err := decodeStrictStringSlice(val)
		if err != nil {
			addErr("invalid_type", `field "keywords" must be an array of strings`)
		} else {
			var filtered []string
			seen := map[string]bool{}
			for _, item := range list {
				t := strings.TrimSpace(item)
				if t == "" || seen[t] {
					continue
				}
				seen[t] = true
				filtered = append(filtered, t)
			}
			m.Keywords = filtered
		}
	}

	// Name validation: required in strict mode; falls back to directory basename if valid.
	if m.Name == "" {
		if strict {
			addErr("missing_name", `field "name" is required in plugin.json`)
		} else if IsValidPluginName(fallbackDir) {
			m.Name = fallbackDir
			addWarn("missing_name", fmt.Sprintf(`field "name" omitted; defaulting to directory name %q`, fallbackDir))
		} else {
			addErr("missing_name", `field "name" is required (directory name is not valid kebab-case)`)
		}
	} else if !IsValidPluginName(m.Name) {
		addErr("invalid_name", fmt.Sprintf(`field "name" (%q) must be kebab-case matching ^[a-z0-9]+(-[a-z0-9]+)*$ (1-64 chars)`, m.Name))
	}

	if strict {
		if m.DisplayName == "" {
			addWarn("missing_display_name", `field "displayName" is recommended`)
		}
		if m.Description == "" {
			addWarn("missing_description", `field "description" is recommended`)
		}
		if m.Version == "" {
			addWarn("missing_version", `field "version" is recommended`)
		}
	}

	return m, findings
}

func strictUnmarshal(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return fmt.Errorf("null value is not allowed")
	}
	return json.Unmarshal(trimmed, dst)
}

func decodeStrictStringSlice(raw json.RawMessage) ([]string, error) {
	var elems []json.RawMessage
	if err := strictUnmarshal(raw, &elems); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(elems))
	for _, el := range elems {
		var s string
		if err := strictUnmarshal(el, &s); err != nil {
			return nil, fmt.Errorf("expected string element")
		}
		out = append(out, s)
	}
	return out, nil
}

func decodeStrictStringMap(raw json.RawMessage) (map[string]string, error) {
	var m map[string]json.RawMessage
	if err := strictUnmarshal(raw, &m); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		var s string
		if err := strictUnmarshal(v, &s); err != nil {
			return nil, fmt.Errorf("entry %q must be a string", k)
		}
		out[k] = s
	}
	return out, nil
}

func decodeStrictAuthor(raw json.RawMessage) (*Author, error) {
	var s string
	if err := strictUnmarshal(raw, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, fmt.Errorf("author string cannot be empty")
		}
		return &Author{Name: s}, nil
	}
	var obj map[string]json.RawMessage
	if err := strictUnmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("must be a string or object")
	}
	a := &Author{}
	for k, v := range obj {
		var sv string
		switch k {
		case "name":
			if err := strictUnmarshal(v, &sv); err != nil {
				return nil, fmt.Errorf("author.name must be a string")
			}
			a.Name = strings.TrimSpace(sv)
		case "email":
			if err := strictUnmarshal(v, &sv); err != nil {
				return nil, fmt.Errorf("author.email must be a string")
			}
			a.Email = strings.TrimSpace(sv)
		case "url":
			if err := strictUnmarshal(v, &sv); err != nil {
				return nil, fmt.Errorf("author.url must be a string")
			}
			a.URL = strings.TrimSpace(sv)
		}
	}
	if a.Name == "" {
		return nil, fmt.Errorf("author.name is required")
	}
	return a, nil
}

func decodeStrictRepository(raw json.RawMessage) (*Repository, error) {
	var s string
	if err := strictUnmarshal(raw, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, fmt.Errorf("repository string cannot be empty")
		}
		return &Repository{URL: s}, nil
	}
	var obj map[string]json.RawMessage
	if err := strictUnmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("must be a string or object")
	}
	r := &Repository{}
	for k, v := range obj {
		var sv string
		switch k {
		case "type":
			if err := strictUnmarshal(v, &sv); err != nil {
				return nil, fmt.Errorf("repository.type must be a string")
			}
			r.Type = strings.TrimSpace(sv)
		case "url":
			if err := strictUnmarshal(v, &sv); err != nil {
				return nil, fmt.Errorf("repository.url must be a string")
			}
			r.URL = strings.TrimSpace(sv)
		}
	}
	if r.URL == "" {
		return nil, fmt.Errorf("repository.url is required")
	}
	return r, nil
}

func validateRelativeLogoPath(raw string) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "data:") {
		return fmt.Errorf("logo %q must be a local relative path inside the plugin directory", s)
	}
	if strings.ContainsRune(s, 0) {
		return fmt.Errorf("logo path contains NUL byte")
	}
	slashed := strings.ReplaceAll(s, `\`, `/`)
	if strings.HasPrefix(slashed, "/") || (len(slashed) >= 2 && slashed[1] == ':') {
		return fmt.Errorf("logo %q must be relative, not absolute", s)
	}
	cleaned := path.Clean(slashed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("logo %q escapes plugin directory", s)
	}
	switch strings.ToLower(path.Ext(cleaned)) {
	case ".svg", ".png", ".jpg", ".jpeg", ".webp":
		return nil
	default:
		return fmt.Errorf("logo %q has unsupported extension (allowed: .svg, .png, .jpg, .jpeg, .webp)", s)
	}
}

// ParseMCPConfig strictly parses Indirect Code's native mcp_config.json (JSONC).
// When isPlugin is true, any ${VAR} placeholder outside ${PLUGIN_ROOT},
// ${PLUGIN_DATA}, and declared server variables emits a warning (ambient OS env
// vars are never expanded for plugin configs).
func ParseMCPConfig(raw []byte, file string, isPlugin bool) (*MCPConfig, []ValidationFinding) {
	if file == "" {
		file = "mcp_config.json"
	}
	var findings []ValidationFinding
	addErr := func(code, msg string) {
		findings = append(findings, ValidationFinding{Severity: SeverityError, Code: code, File: file, Message: msg})
	}
	addWarn := func(code, msg string) {
		findings = append(findings, ValidationFinding{Severity: SeverityWarning, Code: code, File: file, Message: msg})
	}

	stripped, err := StripJSONC(raw)
	if err != nil {
		addErr("invalid_jsonc", err.Error())
		return nil, findings
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(stripped, &top); err != nil || top == nil {
		addErr("invalid_json", fmt.Sprintf("%s must be a JSON object", file))
		return nil, findings
	}
	for k := range top {
		if k != "mcpServers" && k != "$schema" {
			addWarn("unknown_key", fmt.Sprintf("unknown top-level key %q in %s", k, file))
		}
	}
	rawServers, ok := top["mcpServers"]
	if !ok {
		return &MCPConfig{MCPServers: map[string]MCPServerConfig{}}, findings
	}
	var srvMap map[string]json.RawMessage
	if err := strictUnmarshal(rawServers, &srvMap); err != nil {
		addErr("invalid_type", `"mcpServers" must be a JSON object`)
		return nil, findings
	}

	cfg := &MCPConfig{MCPServers: make(map[string]MCPServerConfig, len(srvMap))}
	keys := make([]string, 0, len(srvMap))
	for k := range srvMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	knownSrvFields := map[string]bool{
		"command": true, "args": true, "env": true, "cwd": true,
		"serverUrl": true, "url": true, "headers": true, "oauth": true,
		"variables": true, "disabled": true, "defaultEager": true, "enabledTools": true,
		"disabledTools": true, "tools": true, "timeoutSeconds": true,
		"allowLoopback": true, "allowPrivateLAN": true,
	}

	for _, name := range keys {
		if !serverKeyRe.MatchString(name) {
			addErr("invalid_server_name", fmt.Sprintf("MCP server key %q contains invalid characters", name))
			continue
		}
		var obj map[string]json.RawMessage
		if err := strictUnmarshal(srvMap[name], &obj); err != nil {
			addErr("invalid_type", fmt.Sprintf("mcpServers.%s must be a JSON object", name))
			continue
		}
		serverHasErr := false
		srvErr := func(code, msg string) {
			serverHasErr = true
			addErr(code, fmt.Sprintf("mcpServers.%s: %s", name, msg))
		}
		srvWarn := func(code, msg string) {
			addWarn(code, fmt.Sprintf("mcpServers.%s: %s", name, msg))
		}

		// Explicit rejection of legacy HTTP+SSE transport keys.
		if _, hasSSE := obj["sseUrl"]; hasSSE {
			srvErr("legacy_sse_unsupported", `legacy "sseUrl" HTTP+SSE transport is not supported; use Streamable HTTP ("serverUrl") or a stdio bridge such as "npx -y mcp-remote <url>"`)
		}
		if _, hasHTTPURL := obj["httpUrl"]; hasHTTPURL {
			srvErr("legacy_sse_unsupported", `legacy "httpUrl" key is not supported; use "serverUrl" (Streamable HTTP)`)
		}

		fkeys := make([]string, 0, len(obj))
		for k := range obj {
			fkeys = append(fkeys, k)
		}
		sort.Strings(fkeys)
		for _, k := range fkeys {
			if k == "sseUrl" || k == "httpUrl" {
				continue
			}
			if !knownSrvFields[k] {
				srvWarn("unknown_key", fmt.Sprintf("unknown field %q will be ignored", k))
			}
		}

		var srv MCPServerConfig
		if v, ok := obj["command"]; ok {
			if err := strictUnmarshal(v, &srv.Command); err != nil {
				srvErr("invalid_type", `"command" must be a string`)
			}
		}
		if v, ok := obj["args"]; ok {
			if list, err := decodeStrictStringSlice(v); err != nil {
				srvErr("invalid_type", `"args" must be an array of strings`)
			} else {
				srv.Args = list
			}
		}
		if v, ok := obj["env"]; ok {
			if m, err := decodeStrictStringMap(v); err != nil {
				srvErr("invalid_type", fmt.Sprintf(`"env": %v`, err))
			} else {
				srv.Env = m
			}
		}
		if v, ok := obj["cwd"]; ok {
			if err := strictUnmarshal(v, &srv.Cwd); err != nil {
				srvErr("invalid_type", `"cwd" must be a string`)
			}
		}
		if v, ok := obj["serverUrl"]; ok {
			if err := strictUnmarshal(v, &srv.ServerURL); err != nil {
				srvErr("invalid_type", `"serverUrl" must be a string`)
			}
		}
		if v, ok := obj["url"]; ok {
			if err := strictUnmarshal(v, &srv.URL); err != nil {
				srvErr("invalid_type", `"url" must be a string`)
			}
		}
		if v, ok := obj["headers"]; ok {
			if m, err := decodeStrictStringMap(v); err != nil {
				srvErr("invalid_type", fmt.Sprintf(`"headers": %v`, err))
			} else {
				srv.Headers = m
			}
		}
		if v, ok := obj["disabled"]; ok {
			if err := strictUnmarshal(v, &srv.Disabled); err != nil {
				srvErr("invalid_type", `"disabled" must be a boolean`)
			}
		}
		if v, ok := obj["defaultEager"]; ok {
			if err := strictUnmarshal(v, &srv.DefaultEager); err != nil {
				srvErr("invalid_type", `"defaultEager" must be a boolean`)
			}
		}
		if v, ok := obj["allowLoopback"]; ok {
			if err := strictUnmarshal(v, &srv.AllowLoopback); err != nil {
				srvErr("invalid_type", `"allowLoopback" must be a boolean`)
			}
		}
		if v, ok := obj["allowPrivateLAN"]; ok {
			if err := strictUnmarshal(v, &srv.AllowPrivateLAN); err != nil {
				srvErr("invalid_type", `"allowPrivateLAN" must be a boolean`)
			}
		}
		if v, ok := obj["timeoutSeconds"]; ok {
			if err := strictUnmarshal(v, &srv.TimeoutSeconds); err != nil {
				srvErr("invalid_type", `"timeoutSeconds" must be an integer`)
			}
		}
		if v, ok := obj["enabledTools"]; ok {
			if list, err := decodeStrictStringSlice(v); err != nil {
				srvErr("invalid_type", `"enabledTools" must be an array of strings`)
			} else {
				srv.EnabledTools = list
			}
		}
		if v, ok := obj["disabledTools"]; ok {
			if list, err := decodeStrictStringSlice(v); err != nil {
				srvErr("invalid_type", `"disabledTools" must be an array of strings`)
			} else {
				srv.DisabledTools = list
			}
		}
		if v, ok := obj["oauth"]; ok {
			oa, err := decodeStrictOAuth(v)
			if err != nil {
				srvErr("invalid_type", fmt.Sprintf(`"oauth": %v`, err))
			} else {
				srv.OAuth = oa
			}
		}
		if v, ok := obj["variables"]; ok {
			vars, verrs := decodeStrictVariables(v)
			for _, ve := range verrs {
				srvErr("invalid_variable", ve)
			}
			srv.Variables = vars
		}
		if v, ok := obj["tools"]; ok {
			tmap, terrs := decodeStrictTools(v)
			for _, te := range terrs {
				srvErr("invalid_tool_config", te)
			}
			srv.Tools = tmap
		}

		// Transport validation: mutually exclusive stdio vs streamable-http.
		hasCmd := strings.TrimSpace(srv.Command) != ""
		hasURL := srv.EffectiveURL() != ""
		if hasCmd && hasURL {
			srvErr("ambiguous_transport", `cannot specify both "command" (stdio) and "serverUrl"/"url" (Streamable HTTP)`)
		} else if !hasCmd && !hasURL {
			srvErr("missing_transport", `must specify either "command" (stdio) or "serverUrl"/"url" (Streamable HTTP)`)
		}

		// Validate variable placeholders (${VAR}) without ever expanding ambient OS env.
		validateServerVarRefs(srv, isPlugin, srvWarn)

		if !serverHasErr {
			cfg.MCPServers[name] = srv
		}
	}

	return cfg, findings
}

func decodeStrictOAuth(raw json.RawMessage) (*MCPOAuthConfig, error) {
	var obj map[string]json.RawMessage
	if err := strictUnmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("must be an object")
	}
	oa := &MCPOAuthConfig{}
	if v, ok := obj["clientId"]; ok {
		if err := strictUnmarshal(v, &oa.ClientID); err != nil {
			return nil, fmt.Errorf("clientId must be a string")
		}
	}
	if v, ok := obj["clientSecret"]; ok {
		if err := strictUnmarshal(v, &oa.ClientSecret); err != nil {
			return nil, fmt.Errorf("clientSecret must be a string")
		}
	}
	if v, ok := obj["scopes"]; ok {
		list, err := decodeStrictStringSlice(v)
		if err != nil {
			return nil, fmt.Errorf("scopes must be an array of strings")
		}
		oa.Scopes = list
	}
	return oa, nil
}

func decodeStrictVariables(raw json.RawMessage) ([]MCPVariable, []string) {
	var elems []json.RawMessage
	if err := strictUnmarshal(raw, &elems); err != nil {
		return nil, []string{`"variables" must be an array of objects`}
	}
	var out []MCPVariable
	var errs []string
	seen := map[string]bool{}
	for i, el := range elems {
		var obj map[string]json.RawMessage
		if err := strictUnmarshal(el, &obj); err != nil {
			errs = append(errs, fmt.Sprintf("variables[%d] must be an object", i))
			continue
		}
		var v MCPVariable
		if rawName, ok := obj["name"]; ok {
			if err := strictUnmarshal(rawName, &v.Name); err != nil {
				errs = append(errs, fmt.Sprintf("variables[%d].name must be a string", i))
				continue
			}
		}
		v.Name = strings.TrimSpace(v.Name)
		if v.Name == "" || !varNameRe.MatchString(v.Name) {
			errs = append(errs, fmt.Sprintf("variables[%d].name %q must match ^[A-Za-z_][A-Za-z0-9_]*$", i, v.Name))
			continue
		}
		if v.Name == "PLUGIN_ROOT" || v.Name == "PLUGIN_DATA" {
			errs = append(errs, fmt.Sprintf("variables[%d].name %q is reserved", i, v.Name))
			continue
		}
		if seen[v.Name] {
			errs = append(errs, fmt.Sprintf("duplicate variable name %q", v.Name))
			continue
		}
		seen[v.Name] = true
		if rawTitle, ok := obj["title"]; ok {
			if err := strictUnmarshal(rawTitle, &v.Title); err != nil {
				errs = append(errs, fmt.Sprintf("variables[%d].title must be a string", i))
			}
		}
		if rawDesc, ok := obj["description"]; ok {
			if err := strictUnmarshal(rawDesc, &v.Description); err != nil {
				errs = append(errs, fmt.Sprintf("variables[%d].description must be a string", i))
			}
		}
		if rawLink, ok := obj["link"]; ok {
			if err := strictUnmarshal(rawLink, &v.Link); err != nil {
				errs = append(errs, fmt.Sprintf("variables[%d].link must be a string", i))
			}
		}
		if rawSecret, ok := obj["secret"]; ok {
			var b bool
			if err := strictUnmarshal(rawSecret, &b); err != nil {
				errs = append(errs, fmt.Sprintf("variables[%d].secret must be a boolean", i))
			} else {
				v.Secret = &b
			}
		}
		out = append(out, v)
	}
	return out, errs
}

func decodeStrictTools(raw json.RawMessage) (map[string]MCPToolConfig, []string) {
	var rawMap map[string]json.RawMessage
	if err := strictUnmarshal(raw, &rawMap); err != nil {
		return nil, []string{`"tools" must be a JSON object`}
	}
	out := make(map[string]MCPToolConfig, len(rawMap))
	var errs []string
	for name, el := range rawMap {
		var obj map[string]json.RawMessage
		if err := strictUnmarshal(el, &obj); err != nil {
			errs = append(errs, fmt.Sprintf("tools.%s must be an object", name))
			continue
		}
		var tc MCPToolConfig
		if rawEager, ok := obj["eager"]; ok {
			var b bool
			if err := strictUnmarshal(rawEager, &b); err != nil {
				errs = append(errs, fmt.Sprintf("tools.%s.eager must be a boolean", name))
			} else {
				tc.Eager = &b
			}
		}
		if rawBg, ok := obj["background"]; ok {
			if err := strictUnmarshal(rawBg, &tc.Background); err != nil {
				errs = append(errs, fmt.Sprintf("tools.%s.background must be a string", name))
			} else if tc.Background != "" && tc.Background != "off" && tc.Background != "always" {
				errs = append(errs, fmt.Sprintf(`tools.%s.background must be "off" or "always", got %q`, name, tc.Background))
			}
		}
		out[name] = tc
	}
	return out, errs
}

func validateServerVarRefs(srv MCPServerConfig, isPlugin bool, warn func(code, msg string)) {
	declared := make(map[string]bool, len(srv.Variables))
	for _, v := range srv.Variables {
		declared[v.Name] = true
	}
	checkStr := func(field, s string, allowPathVars bool) {
		matches := varRefRe.FindAllStringSubmatch(s, -1)
		for _, m := range matches {
			ref := m[1]
			if allowPathVars && isPlugin && (ref == "PLUGIN_ROOT" || ref == "PLUGIN_DATA") {
				continue
			}
			if declared[ref] {
				continue
			}
			if isPlugin {
				warn("undeclared_variable", fmt.Sprintf("field %s references ${%s}, which is not declared in variables (plugin configs do not expand OS environment variables)", field, ref))
			} else {
				warn("undeclared_variable", fmt.Sprintf("field %s references ${%s}, which is not declared in variables", field, ref))
			}
		}
	}
	checkStr("command", srv.Command, isPlugin)
	for i, a := range srv.Args {
		checkStr(fmt.Sprintf("args[%d]", i), a, true)
	}
	checkStr("cwd", srv.Cwd, true)
	for k, v := range srv.Env {
		checkStr("env."+k, v, true)
	}
	checkStr("serverUrl", srv.EffectiveURL(), false)
	for k, v := range srv.Headers {
		checkStr("headers."+k, v, false)
	}
	if srv.OAuth != nil {
		checkStr("oauth.clientId", srv.OAuth.ClientID, false)
		checkStr("oauth.clientSecret", srv.OAuth.ClientSecret, false)
	}
}

// ParseHooksSummary validates Indirect Code's native hooks.json schema for
// Phase 1 validation, UI component counting, and SHA-256 hash-pinning.
func ParseHooksSummary(raw []byte, file string) (*HooksSummary, []ValidationFinding) {
	if file == "" {
		file = "hooks.json"
	}
	var findings []ValidationFinding
	addErr := func(code, msg string) {
		findings = append(findings, ValidationFinding{Severity: SeverityError, Code: code, File: file, Message: msg})
	}
	addWarn := func(code, msg string) {
		findings = append(findings, ValidationFinding{Severity: SeverityWarning, Code: code, File: file, Message: msg})
	}

	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])

	stripped, err := StripJSONC(raw)
	if err != nil {
		addErr("invalid_jsonc", err.Error())
		return &HooksSummary{SHA256: digest}, findings
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(stripped, &top); err != nil || top == nil {
		addErr("invalid_json", fmt.Sprintf("%s must be a JSON object", file))
		return &HooksSummary{SHA256: digest}, findings
	}

	summary := &HooksSummary{
		Events:   map[string]int{},
		SHA256:   digest,
		Disabled: map[string]bool{},
	}

	flatEvents := map[string]bool{
		"SessionStart": true, "PreInvocation": true, "PostInvocation": true, "Stop": true,
	}
	groupedEvents := map[string]bool{
		"PreToolUse": true, "PostToolUse": true,
	}

	groupNames := make([]string, 0, len(top))
	for k := range top {
		if k == "$schema" {
			continue
		}
		groupNames = append(groupNames, k)
	}
	sort.Strings(groupNames)

	for _, gname := range groupNames {
		var group map[string]json.RawMessage
		if err := strictUnmarshal(top[gname], &group); err != nil {
			addErr("invalid_hook_group", fmt.Sprintf("hook group %q must be a JSON object", gname))
			continue
		}
		summary.Groups++
		summary.GroupNames = append(summary.GroupNames, gname)

		if rawEn, ok := group["enabled"]; ok {
			var en bool
			if err := strictUnmarshal(rawEn, &en); err != nil {
				addErr("invalid_type", fmt.Sprintf("hook group %q: enabled must be a boolean", gname))
			} else if !en {
				summary.Disabled[gname] = true
			}
		}

		for evName, evRaw := range group {
			if evName == "enabled" {
				continue
			}
			switch {
			case flatEvents[evName]:
				n := validateHookHandlerList(evRaw, gname+"."+evName, addErr)
				summary.Events[evName] += n
				summary.HandlerCount += n
			case groupedEvents[evName]:
				var matchers []json.RawMessage
				if err := strictUnmarshal(evRaw, &matchers); err != nil {
					addErr("invalid_type", fmt.Sprintf("hook group %q.%s must be an array", gname, evName))
					continue
				}
				for i, mRaw := range matchers {
					var mObj map[string]json.RawMessage
					if err := strictUnmarshal(mRaw, &mObj); err != nil {
						addErr("invalid_type", fmt.Sprintf("hook group %q.%s[%d] must be an object", gname, evName, i))
						continue
					}
					if mat, ok := mObj["matcher"]; ok {
						var s string
						if err := strictUnmarshal(mat, &s); err != nil {
							addErr("invalid_type", fmt.Sprintf("hook group %q.%s[%d].matcher must be a string", gname, evName, i))
						}
					}
					hRaw, ok := mObj["hooks"]
					if !ok {
						addErr("missing_hooks", fmt.Sprintf("hook group %q.%s[%d] missing hooks array", gname, evName, i))
						continue
					}
					n := validateHookHandlerList(hRaw, fmt.Sprintf("%s.%s[%d].hooks", gname, evName, i), addErr)
					summary.Events[evName] += n
					summary.HandlerCount += n
				}
			default:
				addWarn("unknown_hook_event", fmt.Sprintf("hook group %q: unknown event %q", gname, evName))
			}
		}
	}

	if len(summary.Disabled) == 0 {
		summary.Disabled = nil
	}
	return summary, findings
}

func validateHookHandlerList(raw json.RawMessage, loc string, addErr func(code, msg string)) int {
	var list []json.RawMessage
	if err := strictUnmarshal(raw, &list); err != nil {
		addErr("invalid_type", fmt.Sprintf("%s must be an array of hook handlers", loc))
		return 0
	}
	valid := 0
	for i, item := range list {
		var obj map[string]json.RawMessage
		if err := strictUnmarshal(item, &obj); err != nil {
			addErr("invalid_type", fmt.Sprintf("%s[%d] must be an object", loc, i))
			continue
		}
		var typ, cmd string
		if v, ok := obj["type"]; ok {
			if err := strictUnmarshal(v, &typ); err != nil {
				addErr("invalid_type", fmt.Sprintf("%s[%d].type must be a string", loc, i))
				continue
			}
		}
		if typ != "command" {
			addErr("invalid_hook_type", fmt.Sprintf(`%s[%d].type must be "command", got %q`, loc, i, typ))
			continue
		}
		if v, ok := obj["command"]; ok {
			if err := strictUnmarshal(v, &cmd); err != nil {
				addErr("invalid_type", fmt.Sprintf("%s[%d].command must be a string", loc, i))
				continue
			}
		}
		if strings.TrimSpace(cmd) == "" {
			addErr("missing_command", fmt.Sprintf("%s[%d].command is required", loc, i))
			continue
		}
		if v, ok := obj["timeout"]; ok {
			var to int
			if err := strictUnmarshal(v, &to); err != nil || to < 0 {
				addErr("invalid_timeout", fmt.Sprintf("%s[%d].timeout must be a non-negative integer", loc, i))
				continue
			}
		}
		valid++
	}
	return valid
}
