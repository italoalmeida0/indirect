package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/mcp"
	"indirect/indirect-code-daemon/packages/plugins"
	"indirect/indirect-code-daemon/packages/skills"
)

var cliMCPServerKeyRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

// ============================================================================
// CONFIG SUBCOMMANDS
// ============================================================================

func isProtectedConfigKey(rawKey string) bool {
	k := strings.ToLower(strings.TrimSpace(rawKey))
	switch k {
	case "daemon_token", "daemontoken",
		"api_key", "apikey",
		"host_id", "hostid",
		"gateway_url", "gatewayurl",
		"trusted_workspaces", "trustedworkspaces":
		return true
	}
	return false
}

func (c *cliContext) runConfig(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		c.printConfigHelp()
		return 0
	}
	sub := strings.ToLower(args[0])
	rest := args[1:]
	switch sub {
	case "show":
		return c.runConfigShow(rest)
	case "get":
		return c.runConfigGet(rest)
	case "set":
		return c.runConfigSet(rest)
	case "unset":
		return c.runConfigUnset(rest)
	case "validate":
		return c.runConfigValidate(rest)
	default:
		return c.fail(1, "unknown_subcommand", fmt.Sprintf("unknown config subcommand %q", sub), "Run 'indirect-code config --help'")
	}
}

func (c *cliContext) printConfigHelp() {
	c.println("Usage: indirect-code config <subcommand> [options]")
	c.println("")
	c.println("Subcommands:")
	c.println("  show [--json]             Print redacted config.json")
	c.println("  get <key> [--json]        Read one redacted config key (e.g. settings.reasoning)")
	c.println("  set <key> <val> [--json]  Update an editable setting (refuses pairing/token keys)")
	c.println("  unset <key> [--json]      Reset an editable setting to its default")
	c.println("  validate [--json]         Validate config.json syntax and settings")
}

func (c *cliContext) loadRedactedConfigMap() (map[string]any, string, int) {
	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "GET", "/v1/config", nil, &resp)
		if err == nil && resp != nil {
			if cfgMap, ok := resp["config"].(map[string]any); ok {
				return cfgMap, "online", 0
			}
			return resp, "online", 0
		}
		if err != nil {
			fb, code := c.handleIPCErrorOrFallback(err, true)
			if !fb {
				return nil, "", code
			}
		}
	}
	cfg, err := loadDaemonConfig(c.paths.DataDir)
	if err != nil {
		return nil, "", c.fail(1, "config_load_failed", fmt.Sprintf("failed to load config.json: %v", err), "Run 'indirect-code doctor' to inspect configuration.")
	}
	return redactConfigForAdmin(cfg), "offline", 0
}

func (c *cliContext) runConfigShow(args []string) int {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			c.printConfigHelp()
			return 0
		}
		return c.fail(1, "unknown_flag", fmt.Sprintf("unknown option %q", a), "")
	}
	m, mode, code := c.loadRedactedConfigMap()
	if code != 0 {
		return code
	}
	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":     true,
			"mode":   mode,
			"config": m,
		})
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	c.println(string(b))
	return 0
}

func lookupConfigPath(m map[string]any, key string) (any, bool) {
	parts := strings.Split(strings.TrimSpace(key), ".")
	if len(parts) == 1 {
		if v, ok := m[parts[0]]; ok {
			return v, true
		}
		if sm, ok := m["settings"].(map[string]any); ok {
			if v, ok := sm[parts[0]]; ok {
				return v, true
			}
		}
		return nil, false
	}
	var cur any = m
	for _, p := range parts {
		cm, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, exists := cm[p]
		if !exists {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

func (c *cliContext) runConfigGet(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		c.printConfigHelp()
		return 0
	}
	key := strings.TrimSpace(args[0])
	m, _, code := c.loadRedactedConfigMap()
	if code != 0 {
		return code
	}
	val, ok := lookupConfigPath(m, key)
	if !ok {
		return c.fail(1, "config_key_not_found", fmt.Sprintf("config key %q not found", key), "Run 'indirect-code config show' to inspect available keys.")
	}
	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":    true,
			"key":   key,
			"value": val,
		})
	}
	switch v := val.(type) {
	case string:
		c.println(v)
	default:
		b, _ := json.MarshalIndent(v, "", "  ")
		c.println(string(b))
	}
	return 0
}

func parseConfigBool(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes", "on":
		return true, nil
	case "false", "0", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("expected boolean (true|false), got %q", raw)
	}
}

func applyEditableConfigChange(cfg *DaemonConfig, rawKey, rawVal string, unset bool) (canonicalKey string, patch map[string]any, err error) {
	key := strings.TrimSpace(rawKey)
	if key == "" {
		return "", nil, fmt.Errorf("config key is required")
	}
	if isProtectedConfigKey(key) {
		return "", nil, fmt.Errorf("config key %q is protected and cannot be modified via CLI", key)
	}
	low := strings.ToLower(key)
	if strings.HasPrefix(low, "settings.") {
		low = strings.TrimPrefix(low, "settings.")
	}

	switch low {
	case "auto_update":
		canonicalKey = "auto_update"
		if unset {
			cfg.AutoUpdate = nil
			return canonicalKey, map[string]any{"auto_update": nil}, nil
		}
		b, berr := parseConfigBool(rawVal)
		if berr != nil {
			return "", nil, berr
		}
		cfg.AutoUpdate = &b
		return canonicalKey, map[string]any{"auto_update": b}, nil

	case "name":
		canonicalKey = "name"
		if unset {
			cfg.Name = ""
			return canonicalKey, map[string]any{"name": ""}, nil
		}
		cfg.Name = strings.TrimSpace(rawVal)
		return canonicalKey, map[string]any{"name": cfg.Name}, nil

	case "model":
		canonicalKey = "settings.model"
		v := strings.TrimSpace(rawVal)
		if unset {
			v = ""
		}
		cfg.Settings.Model = v
		return canonicalKey, map[string]any{"settings": map[string]any{"model": v}}, nil

	case "reasoning":
		canonicalKey = "settings.reasoning"
		v := strings.ToLower(strings.TrimSpace(rawVal))
		if unset {
			v = "medium"
		}
		switch v {
		case "off", "low", "medium", "high":
		default:
			return "", nil, fmt.Errorf("settings.reasoning must be one of off|low|medium|high, got %q", rawVal)
		}
		cfg.Settings.Reasoning = v
		return canonicalKey, map[string]any{"settings": map[string]any{"reasoning": v}}, nil

	case "auto_compact_threshold":
		canonicalKey = "settings.auto_compact_threshold"
		n := 80
		if !unset {
			var perr error
			n, perr = strconv.Atoi(strings.TrimSpace(rawVal))
			if perr != nil || n < 0 || n > 95 {
				return "", nil, fmt.Errorf("settings.auto_compact_threshold must be an integer between 0 and 95, got %q", rawVal)
			}
		}
		cfg.Settings.AutoCompactThreshold = n
		return canonicalKey, map[string]any{"settings": map[string]any{"auto_compact_threshold": n}}, nil

	case "no_auto_title":
		canonicalKey = "settings.no_auto_title"
		b := false
		if !unset {
			var berr error
			b, berr = parseConfigBool(rawVal)
			if berr != nil {
				return "", nil, berr
			}
		}
		cfg.Settings.NoAutoTitle = b
		return canonicalKey, map[string]any{"settings": map[string]any{"no_auto_title": b}}, nil

	case "jail_by_default":
		canonicalKey = "settings.jail_by_default"
		b := true
		if !unset {
			var berr error
			b, berr = parseConfigBool(rawVal)
			if berr != nil {
				return "", nil, berr
			}
		}
		cfg.Settings.JailByDefault = b
		return canonicalKey, map[string]any{"settings": map[string]any{"jail_by_default": b}}, nil

	case "default_access":
		canonicalKey = "settings.default_access"
		v := strings.ToLower(strings.TrimSpace(rawVal))
		if unset {
			v = ""
		}
		switch v {
		case "", "auto", "ask", "full":
		default:
			return "", nil, fmt.Errorf("settings.default_access must be one of auto|ask|full (or empty), got %q", rawVal)
		}
		cfg.Settings.DefaultAccess = v
		return canonicalKey, map[string]any{"settings": map[string]any{"default_access": v}}, nil

	case "sensitive_daemon_read_policy":
		canonicalKey = "settings.sensitive_daemon_read_policy"
		v := strings.ToLower(strings.TrimSpace(rawVal))
		if unset {
			v = "ask"
		}
		switch v {
		case "ask", "allow", "deny":
		default:
			return "", nil, fmt.Errorf("settings.sensitive_daemon_read_policy must be one of ask|allow|deny, got %q", rawVal)
		}
		cfg.Settings.SensitiveDaemonReadPolicy = v
		return canonicalKey, map[string]any{"settings": map[string]any{"sensitive_daemon_read_policy": v}}, nil

	case "shell_pipe_to_interpreter_policy":
		canonicalKey = "settings.shell_pipe_to_interpreter_policy"
		v := strings.ToLower(strings.TrimSpace(rawVal))
		if unset {
			v = "ask"
		}
		switch v {
		case "ask", "allow", "deny":
		default:
			return "", nil, fmt.Errorf("settings.shell_pipe_to_interpreter_policy must be one of ask|allow|deny, got %q", rawVal)
		}
		cfg.Settings.ShellPipeToInterpreterPolicy = v
		return canonicalKey, map[string]any{"settings": map[string]any{"shell_pipe_to_interpreter_policy": v}}, nil

	case "tool_render":
		canonicalKey = "settings.tool_render"
		v := strings.ToLower(strings.TrimSpace(rawVal))
		if unset {
			v = "box"
		}
		if v != "box" && v != "flat" {
			return "", nil, fmt.Errorf("settings.tool_render must be box or flat, got %q", rawVal)
		}
		cfg.Settings.ToolRender = v
		return canonicalKey, map[string]any{"settings": map[string]any{"tool_render": v}}, nil

	case "mid_turn_send":
		canonicalKey = "settings.mid_turn_send"
		v := strings.ToLower(strings.TrimSpace(rawVal))
		if unset {
			v = deliveryQueue
		}
		switch v {
		case deliveryQueue, deliverySteer, deliveryInterrupt:
		default:
			return "", nil, fmt.Errorf("settings.mid_turn_send must be queue|steer|interrupt, got %q", rawVal)
		}
		cfg.Settings.MidTurnSend = v
		return canonicalKey, map[string]any{"settings": map[string]any{"mid_turn_send": v}}, nil

	case "compact_input":
		canonicalKey = "settings.compact_input"
		b := false
		if !unset {
			var berr error
			b, berr = parseConfigBool(rawVal)
			if berr != nil {
				return "", nil, berr
			}
		}
		cfg.Settings.CompactInput = b
		return canonicalKey, map[string]any{"settings": map[string]any{"compact_input": b}}, nil

	case "compact_mode":
		canonicalKey = "settings.compact_mode"
		b := false
		if !unset {
			var berr error
			b, berr = parseConfigBool(rawVal)
			if berr != nil {
				return "", nil, berr
			}
		}
		cfg.Settings.CompactMode = b
		return canonicalKey, map[string]any{"settings": map[string]any{"compact_mode": b}}, nil

	case "recursive_file_suggest":
		canonicalKey = "settings.recursive_file_suggest"
		b := false
		if !unset {
			var berr error
			b, berr = parseConfigBool(rawVal)
			if berr != nil {
				return "", nil, berr
			}
		}
		cfg.Settings.RecursiveFileSuggest = b
		return canonicalKey, map[string]any{"settings": map[string]any{"recursive_file_suggest": b}}, nil

	case "respect_gitignore":
		canonicalKey = "settings.respect_gitignore"
		b := true
		if !unset {
			var berr error
			b, berr = parseConfigBool(rawVal)
			if berr != nil {
				return "", nil, berr
			}
		}
		cfg.Settings.RespectGitignore = b
		return canonicalKey, map[string]any{"settings": map[string]any{"respect_gitignore": b}}, nil

	case "insecure":
		canonicalKey = "settings.insecure"
		b := false
		if !unset {
			var berr error
			b, berr = parseConfigBool(rawVal)
			if berr != nil {
				return "", nil, berr
			}
		}
		cfg.Settings.Insecure = b
		return canonicalKey, map[string]any{"settings": map[string]any{"insecure": b}}, nil

	case "http_proxy":
		canonicalKey = "settings.http_proxy"
		v := strings.TrimSpace(rawVal)
		if unset {
			v = ""
		}
		if err := validateProxyURL(v); err != nil {
			return "", nil, err
		}
		cfg.Settings.HTTPProxy = v
		return canonicalKey, map[string]any{"settings": map[string]any{"http_proxy": v}}, nil

	default:
		return "", nil, fmt.Errorf("unknown or non-editable config key %q", rawKey)
	}
}

func (c *cliContext) mutateConfigCommand(key, val string, unset bool) int {
	if isProtectedConfigKey(key) {
		return c.fail(1, "protected_config_key", fmt.Sprintf("refusing to modify protected identity/credential key %q", key), "Re-pair with 'indirect-code --connect <url>' to change host pairing.")
	}
	// Validate key and value upfront before touching network or disk.
	probeCfg := defaultConfig()
	canonKey, patch, err := applyEditableConfigChange(probeCfg, key, val, unset)
	if err != nil {
		return c.fail(1, "invalid_config_value", err.Error(), "Run 'indirect-code docs config' for allowed editable keys.")
	}

	if c.ipc != nil {
		ipcBody := patch
		if unset && strings.HasPrefix(canonKey, "settings.") {
			ipcBody = map[string]any{
				"unset": []string{strings.TrimPrefix(canonKey, "settings.")},
			}
		}
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "POST", "/v1/config", ipcBody, &resp)
		if err == nil {
			cfgMap, _ := resp["config"].(map[string]any)
			var newVal any
			if cfgMap != nil {
				newVal, _ = lookupConfigPath(cfgMap, canonKey)
			}
			if c.jsonMode {
				out := map[string]any{
					"ok":    true,
					"mode":  "online",
					"key":   canonKey,
					"value": newVal,
				}
				if rev, ok := resp["revision"].(string); ok && rev != "" {
					out["revision"] = rev
				}
				if cfgMap != nil {
					out["config"] = cfgMap
				}
				return c.writeJSON(out)
			}
			c.printf("Updated %s = %v (online).\n", canonKey, newVal)
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	return c.withOfflineWriteLock(func() int {
		cfgPath := configFile(c.paths.DataDir)
		cfg, lerr := loadDaemonConfig(c.paths.DataDir)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				cfg = defaultConfig()
			} else {
				return c.fail(1, "config_load_failed", fmt.Sprintf("cannot safely modify corrupt config.json: %v", lerr), "Repair or restore config.json first.")
			}
		}

		// Create backup before writing.
		var backupPath string
		if _, serr := os.Stat(cfgPath); serr == nil {
			bdir := filepath.Join(c.paths.DataDir, "backups")
			_ = os.MkdirAll(bdir, 0o700)
			backupPath = filepath.Join(bdir, fmt.Sprintf("config-%s.json", time.Now().UTC().Format("20060102-150405")))
			if berr := copySingleFile(cfgPath, backupPath, 0o600); berr != nil {
				return c.fail(1, "backup_failed", fmt.Sprintf("failed to back up config.json: %v", berr), "")
			}
		}

		if _, _, aerr := applyEditableConfigChange(cfg, key, val, unset); aerr != nil {
			return c.fail(1, "invalid_config_value", aerr.Error(), "")
		}
		cfg.Settings = normalizedHarness(cfg.Settings)
		if verr := validateEditableConfig(cfg); verr != nil {
			return c.fail(1, "config_validation_failed", verr.Error(), "")
		}
		if perr := validateProxyURL(cfg.Settings.HTTPProxy); perr != nil {
			return c.fail(1, "config_validation_failed", perr.Error(), "")
		}
		if err := os.MkdirAll(c.paths.DataDir, 0o700); err != nil {
			return c.fail(1, "write_failed", err.Error(), "")
		}
		if err := saveDaemonConfig(c.paths.DataDir, cfg); err != nil {
			return c.fail(1, "write_failed", err.Error(), "")
		}
		// Post-write read-back verification with automatic rollback on error.
		if _, rerr := loadDaemonConfig(c.paths.DataDir); rerr != nil {
			if backupPath != "" {
				_ = copySingleFile(backupPath, cfgPath, 0o600)
			}
			return c.fail(1, "config_rollback", fmt.Sprintf("post-write verification failed and was rolled back: %v", rerr), "")
		}

		redacted := redactConfigForAdmin(cfg)
		newVal, _ := lookupConfigPath(redacted, canonKey)
		if c.jsonMode {
			return c.writeJSON(map[string]any{
				"ok":         true,
				"mode":       "offline",
				"key":        canonKey,
				"value":      newVal,
				"backupPath": backupPath,
			})
		}
		c.printf("Updated %s = %v (offline).\n", canonKey, newVal)
		return 0
	})
}

func (c *cliContext) runConfigSet(args []string) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		c.printConfigHelp()
		return 0
	}
	if len(args) < 2 {
		return c.fail(1, "missing_argument", "key and value are required", "Usage: indirect-code config set <key> <value>")
	}
	return c.mutateConfigCommand(args[0], args[1], false)
}

func (c *cliContext) runConfigUnset(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		c.printConfigHelp()
		return 0
	}
	return c.mutateConfigCommand(args[0], "", true)
}

func (c *cliContext) runConfigValidate(args []string) int {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			c.printConfigHelp()
			return 0
		}
	}
	cfgPath := configFile(c.paths.DataDir)
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return c.fail(1, "config_unreadable", fmt.Sprintf("cannot read %s: %v", cfgPath, err), "")
	}
	var cfg DaemonConfig
	var errs []string
	if jerr := json.Unmarshal(raw, &cfg); jerr != nil {
		errs = append(errs, "invalid JSON: "+jerr.Error())
	} else {
		if verr := validateEditableConfig(&cfg); verr != nil {
			errs = append(errs, verr.Error())
		}
		if perr := validateProxyURL(cfg.Settings.HTTPProxy); perr != nil {
			errs = append(errs, perr.Error())
		}
		if strings.TrimSpace(cfg.GatewayURL) != "" {
			if _, gerr := gatewayHTTPBaseURL(cfg.GatewayURL); gerr != nil {
				errs = append(errs, "invalid gateway_url: "+gerr.Error())
			}
		}
	}
	if len(errs) > 0 {
		if c.jsonMode {
			if code := c.writeJSON(map[string]any{
				"ok":     false,
				"valid":  false,
				"path":   cfgPath,
				"errors": errs,
			}); code != 0 {
				return code
			}
			return 1
		}
		c.printf("Config validation FAILED (%s):\n", cfgPath)
		for _, e := range errs {
			c.printf("  - %s\n", e)
		}
		return 1
	}
	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":    true,
			"valid": true,
			"path":  cfgPath,
		})
	}
	c.printf("Config valid: %s\n", cfgPath)
	return 0
}

// ============================================================================
// PLUGINS SUBCOMMANDS
// ============================================================================

func (c *cliContext) runPlugins(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		c.printPluginsHelp()
		return 0
	}
	sub := strings.ToLower(args[0])
	rest := args[1:]
	switch sub {
	case "list", "ls":
		return c.runPluginsList(rest)
	case "show", "info":
		return c.runPluginsShow(rest)
	case "validate":
		return c.runPluginsValidate(rest)
	case "scaffold", "init":
		return c.runPluginsScaffold(rest)
	case "install":
		return c.runPluginsInstall(rest)
	case "enable":
		return c.runPluginsSetEnabled(rest, true)
	case "disable":
		return c.runPluginsSetEnabled(rest, false)
	case "set-var":
		return c.runPluginsSetVar(rest)
	case "uninstall", "remove", "rm":
		return c.runPluginsUninstall(rest)
	case "reload":
		return c.runPluginsReload(rest)
	default:
		return c.fail(1, "unknown_subcommand", fmt.Sprintf("unknown plugins subcommand %q", sub), "Run 'indirect-code plugins --help'")
	}
}

func (c *cliContext) printPluginsHelp() {
	c.println("Usage: indirect-code plugins <subcommand> [options]")
	c.println("")
	c.println("Subcommands:")
	c.println("  list [--json]                                         List installed plugins")
	c.println("  show <id> [--json]                                    Show plugin manifest, components, and findings")
	c.println("  validate <dir> [--strict] [--json]                    Validate manifest, skills (QuickJS), hooks, rules, MCPs, symlinks")
	c.println("  scaffold <name> [--dir PATH] [--with-skill]           Generate a valid Indirect Code plugin skeleton")
	c.println("                  [--with-hook] [--with-mcp] [--with-rule]")
	c.println("  install <src> [--source-type local|git|archive]       Install a plugin into global scope")
	c.println("                [--mode copy|link] [--ref REF] [--subpath SUB] [--dir ID] [--overwrite] [--dry-run]")
	c.println("  enable <id> [--json]                                  Enable an installed plugin")
	c.println("  disable <id> [--json]                                 Disable an installed plugin")
	c.println("  set-var <id> <key> <val> [--unset] [--from-env VAR]   Configure a plugin secret/variable")
	c.println("  uninstall <id> --yes [--purge-data] [--json]          Uninstall a global plugin")
	c.println("  reload [--json]                                       Trigger live plugin rescan")
}

// validatePluginDirFull runs packages/plugins structural/manifest/hooks/MCP/
// symlink validation PLUS real QuickJS evaluation of skills/*.js, reserved
// builtin collision checks, and dangerous MCP env injection checks.
func validatePluginDirFull(dir string, strict bool) (*plugins.Plugin, []plugins.ValidationFinding) {
	pl, findings := plugins.ValidateDir(dir, strict)
	if pl == nil {
		return nil, findings
	}
	addErr := func(code, file, msg string) {
		findings = append(findings, plugins.ValidationFinding{
			Severity: plugins.SeverityError,
			Code:     code,
			File:     file,
			Message:  msg,
		})
	}

	// Check MCP servers for dangerous env injection keys.
	if pl.MCPConfig != nil {
		names := make([]string, 0, len(pl.MCPConfig.MCPServers))
		for k := range pl.MCPConfig.MCPServers {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, srvName := range names {
			srv := pl.MCPConfig.MCPServers[srvName]
			if bad := findDangerousMCPEnvKeys(srv.Env); len(bad) > 0 {
				addErr("dangerous_mcp_env", "mcp_config.json", fmt.Sprintf("mcpServers.%s sets disallowed env variable(s): %s", srvName, strings.Join(bad, ", ")))
			}
		}
	}

	// Run real QuickJS skill evaluation on skills/*.js + check builtin collisions.
	if len(pl.SkillFiles) > 0 {
		skillsPath := filepath.Join(pl.RootDir, "skills")
		builtins := builtinSkillSources()

		// 1. Check file stems and raw skill names against reserved builtins.
		roots := make([]skills.Source, 0, len(pl.SkillFiles))
		for _, fp := range pl.SkillFiles {
			rel, _ := filepath.Rel(pl.RootDir, fp)
			relSlash := filepath.ToSlash(rel)
			stem := skills.ModuleStem(fp)
			if isReservedBuiltinStem(stem) {
				addErr("reserved_builtin_collision", relSlash, fmt.Sprintf("skill file stem %q collides with a reserved built-in skill stem", stem))
			}
			data, rerr := os.ReadFile(fp)
			if rerr != nil {
				addErr("skill_read_error", relSlash, rerr.Error())
				continue
			}
			roots = append(roots, skills.Source{Path: fp, Data: data})
		}

		// 2. Evaluate in real QuickJS sandbox (both raw and namespaced plugin view).
		rawMap, rawErrs := skills.LoadSet(roots, builtins)
		for _, se := range rawErrs {
			addErr("invalid_skill", "skills", sanitizeSkillErrorPath(se.Error(), skillsPath))
		}
		for rawName, sk := range rawMap {
			if isReservedBuiltinName(rawName) {
				rel, _ := filepath.Rel(pl.RootDir, sk.Path)
				addErr("reserved_builtin_collision", filepath.ToSlash(rel), fmt.Sprintf("skill name %q collides with a reserved built-in skill name", rawName))
			}
		}

		if _, plErrs := skills.LoadPluginSkillSources(pl.Dir, pl.EffectiveName(), pl.EffectiveDisplayName(), pl.Scope, roots, builtins); len(plErrs) > 0 {
			seen := map[string]bool{}
			for _, e := range rawErrs {
				seen[e.Error()] = true
			}
			for _, se := range plErrs {
				if seen[se.Error()] {
					continue
				}
				addErr("invalid_plugin_skill", "skills", sanitizeSkillErrorPath(se.Error(), skillsPath))
			}
		}
	}

	pl.Findings = findings
	return pl, findings
}

func (c *cliContext) runPluginsList(args []string) int {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			c.printPluginsHelp()
			return 0
		}
		return c.fail(1, "unknown_flag", fmt.Sprintf("unknown option %q", a), "")
	}

	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "GET", "/v1/plugins", nil, &resp)
		if err == nil && resp != nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			if list, ok := resp["plugins"].([]any); ok {
				if len(list) == 0 {
					c.println("No plugins installed.")
					return 0
				}
				for _, item := range list {
					if m, ok := item.(map[string]any); ok {
						c.printf("%-24s %-10s %-10s %s\n", fmt.Sprint(m["dir"]), fmt.Sprint(m["scope"]), fmt.Sprint(m["status"]), fmt.Sprint(m["description"]))
					}
				}
				return 0
			}
		} else if err != nil {
			fb, code := c.handleIPCErrorOrFallback(err, true)
			if !fb {
				return code
			}
		}
	}

	cfg, _ := loadDaemonConfig(c.paths.DataDir)
	globalPlugins, _ := plugins.LoadDir(filepath.Join(c.paths.RootDir, "plugins"), plugins.ScopeGlobal)
	type item struct {
		ID          string `json:"id"`
		Dir         string `json:"dir"`
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
		Version     string `json:"version,omitempty"`
		Description string `json:"description,omitempty"`
		Scope       string `json:"scope"`
		Enabled     bool   `json:"enabled"`
		Status      string `json:"status"`
		SkillCount  int    `json:"skillCount"`
		MCPCount    int    `json:"mcpCount"`
		RuleCount   int    `json:"ruleCount"`
		HookCount   int    `json:"hookCount"`
		Errors      int    `json:"errorCount"`
	}
	out := make([]item, 0, len(globalPlugins))
	for _, pl := range globalPlugins {
		errCnt, _ := countFindings(pl.Findings)
		enabled := errCnt == 0 && !pl.Manifest.Disabled
		if cfg != nil {
			if ps, ok := cfg.Plugins[pl.Dir]; ok && ps.Enabled != nil {
				enabled = *ps.Enabled && errCnt == 0
			}
		}
		status := "disabled"
		if errCnt > 0 {
			status = "error"
		} else if enabled {
			status = "enabled"
		}
		mcpCount := 0
		if pl.MCPConfig != nil {
			mcpCount = len(pl.MCPConfig.MCPServers)
		}
		hookCount := 0
		if pl.Hooks != nil {
			hookCount = pl.Hooks.HandlerCount
		}
		out = append(out, item{
			ID:          makePluginID(pl.Scope, "", pl.Dir),
			Dir:         pl.Dir,
			Name:        pl.EffectiveName(),
			DisplayName: pl.EffectiveDisplayName(),
			Version:     pl.Manifest.Version,
			Description: pl.Manifest.Description,
			Scope:       pl.Scope,
			Enabled:     enabled,
			Status:      status,
			SkillCount:  len(pl.SkillFiles),
			MCPCount:    mcpCount,
			RuleCount:   len(pl.RuleFiles),
			HookCount:   hookCount,
			Errors:      errCnt,
		})
	}
	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":      true,
			"mode":    "offline",
			"plugins": out,
		})
	}
	if len(out) == 0 {
		c.println("No global plugins installed.")
		return 0
	}
	c.printf("%-24s %-10s %-10s %s\n", "DIR", "SCOPE", "STATUS", "DESCRIPTION")
	for _, it := range out {
		c.printf("%-24s %-10s %-10s %s\n", it.Dir, it.Scope, it.Status, it.Description)
	}
	return 0
}

func resolveGlobalPluginDirID(rawID string) string {
	s := strings.TrimSpace(rawID)
	s = strings.TrimPrefix(s, "global:")
	return s
}

func (c *cliContext) runPluginsShow(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		c.printPluginsHelp()
		return 0
	}
	rawID := strings.TrimSpace(args[0])
	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "GET", "/v1/plugins/"+url.PathEscape(rawID), nil, &resp)
		if err == nil && resp != nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			b, _ := json.MarshalIndent(resp, "", "  ")
			c.println(string(b))
			return 0
		}
		if err != nil {
			fb, code := c.handleIPCErrorOrFallback(err, true)
			if !fb {
				return code
			}
		}
	}

	dirID := resolveGlobalPluginDirID(rawID)
	if !plugins.IsValidInstallDir(dirID) {
		return c.fail(1, "invalid_plugin_id", fmt.Sprintf("invalid plugin id %q", rawID), "")
	}
	pluginRoot := filepath.Join(c.paths.RootDir, "plugins", dirID)
	if _, err := os.Stat(pluginRoot); err != nil {
		return c.fail(1, "plugin_not_found", fmt.Sprintf("plugin %q not found", rawID), "Run 'indirect-code plugins list' to list installed plugins.")
	}
	pl, findings := validatePluginDirFull(pluginRoot, false)
	secStore, _ := plugins.NewSecretStore(filepath.Join(c.paths.DataDir, "mcp_secrets.json"))
	configuredVars := map[string]bool{}
	if secStore != nil {
		configuredVars = secStore.ConfiguredKeys(plugins.SecretScopePlugin(dirID))
	}
	var varSummaries []map[string]any
	for _, v := range pl.RequiredVariables() {
		varSummaries = append(varSummaries, map[string]any{
			"serverKey":   v.ServerKey,
			"name":        v.Name,
			"title":       v.Title,
			"description": v.Description,
			"secret":      v.Secret,
			"configured":  configuredVars[v.Name],
		})
	}
	payload := map[string]any{
		"ok":         true,
		"mode":       "offline",
		"id":         makePluginID(pl.Scope, "", pl.Dir),
		"dir":        pl.Dir,
		"rootDir":    pl.RootDir,
		"manifest":   pl.Manifest,
		"skillFiles": pl.SkillFiles,
		"ruleFiles":  pl.RuleFiles,
		"hooks":      pl.Hooks,
		"variables":  varSummaries,
		"findings":   findings,
	}
	if c.jsonMode {
		return c.writeJSON(payload)
	}
	c.printf("Plugin: %s (%s)\n", pl.EffectiveDisplayName(), pl.Dir)
	c.printf("  Version:     %s\n", pl.Manifest.Version)
	c.printf("  Description: %s\n", pl.Manifest.Description)
	c.printf("  Path:        %s\n", pl.RootDir)
	c.printf("  Skills:      %d  Rules: %d\n", len(pl.SkillFiles), len(pl.RuleFiles))
	if pl.MCPConfig != nil {
		c.printf("  MCPs:        %d\n", len(pl.MCPConfig.MCPServers))
	}
	if pl.Hooks != nil {
		c.printf("  Hooks:       %d handler(s) in %d group(s)\n", pl.Hooks.HandlerCount, pl.Hooks.Groups)
	}
	if len(findings) > 0 {
		c.println("  Findings:")
		for _, f := range findings {
			c.printf("    - [%s] %s (%s): %s\n", f.Severity, f.Code, f.File, f.Message)
		}
	}
	return 0
}

func (c *cliContext) runPluginsValidate(args []string) int {
	var (
		dir    string
		strict bool
	)
	for _, a := range args {
		switch a {
		case "--strict":
			strict = true
		case "-h", "--help":
			c.printPluginsHelp()
			return 0
		default:
			if strings.HasPrefix(a, "-") {
				return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
			}
			if dir == "" {
				dir = a
			}
		}
	}
	if dir == "" {
		return c.fail(1, "missing_argument", "plugin directory path is required", "Usage: indirect-code plugins validate <dir> [--strict] [--json]")
	}
	pl, findings := validatePluginDirFull(resolvePath(dir), strict)
	if findings == nil {
		findings = []plugins.ValidationFinding{}
	}
	errCnt, warnCnt := countFindings(findings)
	ok := errCnt == 0
	if c.jsonMode {
		payload := map[string]any{
			"ok":           ok,
			"valid":        ok,
			"dir":          dir,
			"strict":       strict,
			"errorCount":   errCnt,
			"warningCount": warnCnt,
			"findings":     findings,
		}
		if pl != nil {
			payload["name"] = pl.EffectiveName()
			payload["skillCount"] = len(pl.SkillFiles)
			payload["ruleCount"] = len(pl.RuleFiles)
			if pl.MCPConfig != nil {
				payload["mcpCount"] = len(pl.MCPConfig.MCPServers)
			}
			if pl.Hooks != nil {
				payload["hookCount"] = pl.Hooks.HandlerCount
			}
		}
		if code := c.writeJSON(payload); code != 0 {
			return code
		}
		if !ok {
			return 1
		}
		return 0
	}
	if ok {
		c.printf("Plugin valid: %s (%d warning(s))\n", dir, warnCnt)
	} else {
		c.printf("Plugin validation FAILED: %s (%d error(s), %d warning(s))\n", dir, errCnt, warnCnt)
	}
	for _, f := range findings {
		c.printf("  [%s] %s (%s): %s\n", f.Severity, f.Code, f.File, f.Message)
	}
	if !ok {
		return 1
	}
	return 0
}

func (c *cliContext) runPluginsScaffold(args []string) int {
	var (
		name      string
		targetDir string
		withSkill bool
		withHook  bool
		withMCP   bool
		withRule  bool
	)
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--dir" && i+1 < len(args):
			i++
			targetDir = args[i]
		case strings.HasPrefix(a, "--dir="):
			targetDir = strings.TrimPrefix(a, "--dir=")
		case a == "--with-skill":
			withSkill = true
		case a == "--with-hook":
			withHook = true
		case a == "--with-mcp":
			withMCP = true
		case a == "--with-rule":
			withRule = true
		case a == "-h" || a == "--help":
			c.printPluginsHelp()
			return 0
		case strings.HasPrefix(a, "-"):
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
		default:
			if name == "" {
				name = strings.TrimSpace(a)
			}
		}
	}
	if name == "" {
		return c.fail(1, "missing_argument", "plugin name is required", "Usage: indirect-code plugins scaffold <kebab-name> [--dir PATH] [--with-skill] [--with-hook] [--with-mcp] [--with-rule]")
	}
	if !plugins.IsValidPluginName(name) {
		return c.fail(1, "invalid_plugin_name", fmt.Sprintf("plugin name %q must be kebab-case matching ^[a-z0-9]+(-[a-z0-9]+)*$ (1-64 chars)", name), "")
	}
	if !withSkill && !withHook && !withMCP && !withRule {
		withSkill = true
	}

	if targetDir == "" {
		targetDir = filepath.Join(".", name)
	} else {
		targetDir = resolvePath(targetDir)
	}
	if abs, err := filepath.Abs(targetDir); err == nil {
		targetDir = abs
	}

	if entries, err := os.ReadDir(targetDir); err == nil && len(entries) > 0 {
		return c.fail(1, "target_not_empty", fmt.Sprintf("target directory %s already exists and is not empty", targetDir), "Choose a new --dir path or empty the directory first.")
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return c.fail(1, "mkdir_failed", err.Error(), "")
	}

	displayName := titleCaseKebab(name)
	var created []string
	writeFile := func(rel string, content string) error {
		dst := filepath.Join(targetDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, []byte(content), 0o644); err != nil {
			return err
		}
		created = append(created, rel)
		return nil
	}

	manifestObj := map[string]any{
		"name":        name,
		"displayName": displayName,
		"description": fmt.Sprintf("%s plugin for Indirect Code.", displayName),
		"version":     "0.1.0",
		"keywords":    []string{name},
	}
	manifestBytes, _ := json.MarshalIndent(manifestObj, "", "  ")
	if err := writeFile("plugin.json", string(manifestBytes)+"\n"); err != nil {
		return c.fail(1, "write_failed", err.Error(), "")
	}
	if err := writeFile("README.md", fmt.Sprintf("# %s\n\nIndirect Code plugin `%s`.\n\n## Validate & Install\n\n```bash\nindirect-code plugins validate %s --strict\nindirect-code plugins install %s\n```\n", displayName, name, targetDir, targetDir)); err != nil {
		return c.fail(1, "write_failed", err.Error(), "")
	}

	if withSkill {
		stem := strings.ReplaceAll(name, "-", "_")
		if isReservedBuiltinStem(stem) || isReservedBuiltinName(stem) {
			stem = stem + "_skill"
		}
		skillSrc := fmt.Sprintf(`export default {
  name: %q,
  description: %q,
  usable: "ask",
  mode: "agentic",
  body: %q,
};
`, stem, fmt.Sprintf("Helper skill provided by %s.", displayName), fmt.Sprintf("Follow the %s plugin workflow and verify all changes cleanly.", displayName))
		if err := writeFile("skills/"+stem+".js", skillSrc); err != nil {
			return c.fail(1, "write_failed", err.Error(), "")
		}
	}

	if withRule {
		ruleSrc := fmt.Sprintf("# %s Rules\n\n- Keep changes scoped, tested, and aligned with repository conventions.\n", displayName)
		if err := writeFile("rules/AGENTS.md", ruleSrc); err != nil {
			return c.fail(1, "write_failed", err.Error(), "")
		}
	}

	if withHook {
		hooksObj := map[string]any{
			"default": map[string]any{
				"enabled": true,
				"SessionStart": []map[string]any{
					{
						"type":    "command",
						"command": fmt.Sprintf("echo '%s plugin active'", name),
						"timeout": 10,
					},
				},
			},
		}
		hooksBytes, _ := json.MarshalIndent(hooksObj, "", "  ")
		if err := writeFile("hooks.json", string(hooksBytes)+"\n"); err != nil {
			return c.fail(1, "write_failed", err.Error(), "")
		}
	}

	if withMCP {
		serverKey := strings.ReplaceAll(name, "-", "_")
		mcpObj := map[string]any{
			"mcpServers": map[string]any{
				serverKey: map[string]any{
					"command": "node",
					"args":    []string{"${PLUGIN_ROOT}/server.js"},
					"env": map[string]string{
						"PLUGIN_DATA_DIR": "${PLUGIN_DATA}",
					},
					"disabled": true,
				},
			},
		}
		mcpBytes, _ := json.MarshalIndent(mcpObj, "", "  ")
		if err := writeFile("mcp_config.json", string(mcpBytes)+"\n"); err != nil {
			return c.fail(1, "write_failed", err.Error(), "")
		}
	}

	// Self-validate scaffolded plugin immediately so we guarantee validity.
	_, findings := validatePluginDirFull(targetDir, true)
	errCnt, _ := countFindings(findings)
	if errCnt > 0 {
		return c.fail(1, "scaffold_invalid", fmt.Sprintf("scaffolded plugin failed self-validation: %v", findings), "")
	}

	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":       true,
			"name":     name,
			"dir":      targetDir,
			"files":    created,
			"findings": findings,
		})
	}
	c.printf("Scaffolded plugin %q at %s\n", name, targetDir)
	for _, f := range created {
		c.printf("  + %s\n", f)
	}
	c.printf("Validate: indirect-code plugins validate %s --strict\n", targetDir)
	return 0
}

func titleCaseKebab(kebab string) string {
	parts := strings.Split(kebab, "-")
	for i, p := range parts {
		if len(p) > 0 {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, " ")
}

func detectPluginSourceType(src string) string {
	low := strings.ToLower(strings.TrimSpace(src))
	if strings.HasPrefix(low, "https://") || strings.HasPrefix(low, "http://") || strings.HasSuffix(low, ".git") {
		return "git"
	}
	if strings.HasSuffix(low, ".zip") || strings.HasSuffix(low, ".tar.gz") || strings.HasSuffix(low, ".tgz") {
		return "archive"
	}
	return "local"
}

func findingsToAnySlice(findings []plugins.ValidationFinding) []any {
	if len(findings) == 0 {
		return nil
	}
	out := make([]any, 0, len(findings))
	for _, f := range findings {
		out = append(out, map[string]any{
			"severity": string(f.Severity),
			"code":     f.Code,
			"file":     f.File,
			"message":  f.Message,
		})
	}
	return out
}

func (c *cliContext) runPluginsInstall(args []string) int {
	var (
		src        string
		sourceType string
		mode       = "copy"
		ref        string
		subpath    string
		dirID      string
		overwrite  bool
		dryRun     bool
	)
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--source-type" && i+1 < len(args):
			i++
			sourceType = strings.ToLower(strings.TrimSpace(args[i]))
		case strings.HasPrefix(a, "--source-type="):
			sourceType = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(a, "--source-type=")))
		case a == "--mode" && i+1 < len(args):
			i++
			mode = strings.ToLower(strings.TrimSpace(args[i]))
		case strings.HasPrefix(a, "--mode="):
			mode = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(a, "--mode=")))
		case a == "--ref" && i+1 < len(args):
			i++
			ref = args[i]
		case strings.HasPrefix(a, "--ref="):
			ref = strings.TrimPrefix(a, "--ref=")
		case a == "--subpath" && i+1 < len(args):
			i++
			subpath = args[i]
		case strings.HasPrefix(a, "--subpath="):
			subpath = strings.TrimPrefix(a, "--subpath=")
		case a == "--dir" && i+1 < len(args):
			i++
			dirID = args[i]
		case strings.HasPrefix(a, "--dir="):
			dirID = strings.TrimPrefix(a, "--dir=")
		case a == "--overwrite":
			overwrite = true
		case a == "--dry-run":
			dryRun = true
		case a == "-h" || a == "--help":
			c.printPluginsHelp()
			return 0
		case strings.HasPrefix(a, "-"):
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
		default:
			if src == "" {
				src = a
			}
		}
	}
	if src == "" {
		return c.fail(1, "missing_argument", "plugin source path or URL is required", "Usage: indirect-code plugins install <src> [options]")
	}
	if sourceType == "" {
		sourceType = detectPluginSourceType(src)
	}
	ipcSrc := src
	if sourceType == "local" || sourceType == "archive" {
		resolved := resolvePath(src)
		if abs, aerr := filepath.Abs(resolved); aerr == nil {
			ipcSrc = abs
		} else {
			ipcSrc = resolved
		}
	}

	if c.ipc != nil {
		cl := *c.ipc
		cl.timeout = cliLongIPCTimeout
		var resp map[string]any
		err := cl.doJSON(context.Background(), "POST", "/v1/plugins/install", map[string]any{
			"source":     ipcSrc,
			"sourceType": sourceType,
			"scope":      plugins.ScopeGlobal,
			"mode":       mode,
			"ref":        ref,
			"subpath":    subpath,
			"dir":        dirID,
			"overwrite":  overwrite,
			"dryRun":     dryRun,
		}, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			if dryRun {
				c.printf("Dry run: plugin %v validated cleanly (online, no files installed).\n", resp["dir"])
			} else {
				c.printf("Installed plugin %v (online).\n", resp["dir"])
			}
			if ns, ok := resp["nextStep"].(string); ok && strings.TrimSpace(ns) != "" {
				c.printf("Next: %s\n", ns)
			}
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	doInstall := func() int {
		pluginsDir := filepath.Join(c.paths.RootDir, "plugins")
		opts := plugins.InstallOptions{
			PluginsDir: pluginsDir,
			Scope:      plugins.ScopeGlobal,
			Dir:        dirID,
			Mode:       mode,
			Ref:        ref,
			Subpath:    subpath,
			DryRun:     dryRun,
			Overwrite:  overwrite,
		}
		ctx, cancel := context.WithTimeout(context.Background(), pluginInstallGitTimeout)
		defer cancel()

		var (
			res *plugins.InstallResult
			err error
		)
		switch sourceType {
		case "local":
			// Validate QuickJS skills too before committing local source.
			localPath := resolvePath(src)
			checkPath := localPath
			if subpath != "" {
				checkPath = filepath.Join(localPath, filepath.FromSlash(subpath))
			}
			if _, f := validatePluginDirFull(checkPath, false); plugins.HasErrorFindings(f) {
				return c.failWithFindings(1, "plugin_validation_failed", "plugin failed validation before install", fmt.Sprintf("Run 'indirect-code plugins validate %s' for details.", checkPath), findingsToAnySlice(f))
			}
			res, err = plugins.InstallLocal(ctx, localPath, opts)
		case "git":
			res, err = plugins.InstallGit(ctx, src, opts)
		case "archive":
			res, err = plugins.InstallArchive(ctx, resolvePath(src), opts)
		default:
			return c.fail(1, "invalid_source_type", fmt.Sprintf("unsupported sourceType %q (expected local, git, or archive)", sourceType), "")
		}
		if err != nil {
			var f []any
			if res != nil && len(res.Findings) > 0 {
				f = findingsToAnySlice(res.Findings)
			}
			return c.failWithFindings(1, "plugin_install_failed", err.Error(), "", f)
		}

		if !dryRun {
			_ = os.MkdirAll(filepath.Join(c.paths.RootDir, "plugin_data", res.Dir), 0o700)
			cfg, lerr := loadDaemonConfig(c.paths.DataDir)
			if lerr != nil {
				if os.IsNotExist(lerr) {
					cfg = defaultConfig()
				} else {
					return c.fail(1, "config_load_failed", lerr.Error(), "")
				}
			}
			if cfg.Plugins == nil {
				cfg.Plugins = map[string]PluginState{}
			}
			now := time.Now().UnixMilli()
			digest := ""
			if res.Plugin != nil {
				digest = res.Plugin.Digest
			}
			cfg.Plugins[res.Dir] = PluginState{
				Source:         sourceType,
				SourceRef:      src,
				Mode:           mode,
				InstalledAt:    now,
				UpdatedAt:      now,
				ApprovedDigest: digest,
			}
			if err := saveDaemonConfig(c.paths.DataDir, cfg); err != nil {
				return c.fail(1, "config_save_failed", err.Error(), "")
			}
		}

		if c.jsonMode {
			return c.writeJSON(map[string]any{
				"ok":         true,
				"mode":       "offline",
				"dir":        res.Dir,
				"targetPath": res.TargetPath,
				"dryRun":     dryRun,
				"findings":   res.Findings,
			})
		}
		if dryRun {
			c.printf("Dry run OK: plugin %q validated cleanly.\n", res.Dir)
		} else {
			c.printf("Installed plugin %q to %s\n", res.Dir, res.TargetPath)
		}
		return 0
	}

	if dryRun {
		return doInstall()
	}
	return c.withOfflineWriteLock(doInstall)
}

func (c *cliContext) runPluginsSetEnabled(args []string, enabled bool) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		c.printPluginsHelp()
		return 0
	}
	rawID := strings.TrimSpace(args[0])
	action := "enable"
	if !enabled {
		action = "disable"
	}

	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "POST", "/v1/plugins/"+url.PathEscape(rawID)+"/"+action, map[string]any{"enabled": enabled}, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			c.printf("Plugin %s %sd (online).\n", rawID, action)
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	dirID := resolveGlobalPluginDirID(rawID)
	if !plugins.IsValidInstallDir(dirID) {
		return c.fail(1, "invalid_plugin_id", fmt.Sprintf("invalid plugin id %q", rawID), "")
	}
	return c.withOfflineWriteLock(func() int {
		if _, err := os.Stat(filepath.Join(c.paths.RootDir, "plugins", dirID)); err != nil {
			return c.fail(1, "plugin_not_found", fmt.Sprintf("plugin %q not found", rawID), "")
		}
		cfg, lerr := loadDaemonConfig(c.paths.DataDir)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				cfg = defaultConfig()
			} else {
				return c.fail(1, "config_load_failed", lerr.Error(), "")
			}
		}
		if cfg.Plugins == nil {
			cfg.Plugins = map[string]PluginState{}
		}
		ps := cfg.Plugins[dirID]
		en := enabled
		ps.Enabled = &en
		ps.UpdatedAt = time.Now().UnixMilli()
		cfg.Plugins[dirID] = ps
		if err := saveDaemonConfig(c.paths.DataDir, cfg); err != nil {
			return c.fail(1, "config_save_failed", err.Error(), "")
		}
		if c.jsonMode {
			return c.writeJSON(map[string]any{
				"ok":      true,
				"mode":    "offline",
				"dir":     dirID,
				"enabled": enabled,
			})
		}
		c.printf("Plugin %s %sd (offline).\n", dirID, action)
		return 0
	})
}

func (c *cliContext) runPluginsSetVar(args []string) int {
	var (
		positional []string
		unset      bool
		fromEnv    string
	)
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--unset":
			unset = true
		case a == "--from-env" && i+1 < len(args):
			i++
			fromEnv = args[i]
		case strings.HasPrefix(a, "--from-env="):
			fromEnv = strings.TrimPrefix(a, "--from-env=")
		case a == "-h" || a == "--help":
			c.printPluginsHelp()
			return 0
		case strings.HasPrefix(a, "-"):
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
		default:
			positional = append(positional, a)
		}
	}
	if len(positional) < 2 {
		return c.fail(1, "missing_argument", "plugin ID and variable key are required", "Usage: indirect-code plugins set-var <id> <key> <val> [--unset] [--from-env ENV]")
	}
	rawID := strings.TrimSpace(positional[0])
	varKey := strings.TrimSpace(positional[1])
	var varVal string
	if !unset {
		switch {
		case fromEnv != "":
			var ok bool
			varVal, ok = os.LookupEnv(fromEnv)
			if !ok {
				return c.fail(1, "env_not_set", fmt.Sprintf("environment variable %q is not set", fromEnv), "")
			}
		case len(positional) >= 3:
			varVal = positional[2]
		default:
			return c.fail(1, "missing_argument", "variable value is required (or pass --unset / --from-env)", "")
		}
	}

	if c.ipc != nil {
		varsPayload := map[string]any{}
		if unset || varVal == "" {
			varsPayload[varKey] = nil
		} else {
			varsPayload[varKey] = varVal
		}
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "POST", "/v1/plugins/"+url.PathEscape(rawID)+"/vars", map[string]any{
			"variables": varsPayload,
		}, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(map[string]any{"ok": true, "mode": "online", "id": rawID, "key": varKey, "configured": !unset && varVal != ""})
			}
			c.printf("Updated variable %s for plugin %s (online).\n", varKey, rawID)
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	dirID := resolveGlobalPluginDirID(rawID)
	if !plugins.IsValidInstallDir(dirID) {
		return c.fail(1, "invalid_plugin_id", fmt.Sprintf("invalid plugin id %q", rawID), "")
	}
	return c.withOfflineWriteLock(func() int {
		secStore, err := plugins.NewSecretStore(filepath.Join(c.paths.DataDir, "mcp_secrets.json"))
		if err != nil {
			return c.fail(1, "secret_store_error", err.Error(), "")
		}
		scope := plugins.SecretScopePlugin(dirID)
		if unset || varVal == "" {
			err = secStore.Set(scope, nil, []string{varKey})
		} else {
			err = secStore.Set(scope, map[string]string{varKey: varVal}, nil)
		}
		if err != nil {
			return c.fail(1, "secret_store_error", err.Error(), "")
		}
		if c.jsonMode {
			return c.writeJSON(map[string]any{
				"ok":         true,
				"mode":       "offline",
				"dir":        dirID,
				"key":        varKey,
				"configured": !unset && varVal != "",
			})
		}
		c.printf("Saved variable %s for plugin %s (value redacted).\n", varKey, dirID)
		return 0
	})
}

func (c *cliContext) runPluginsUninstall(args []string) int {
	var (
		rawID     string
		yes       bool
		purgeData bool
	)
	for _, a := range args {
		switch a {
		case "--yes", "-y":
			yes = true
		case "--purge-data":
			purgeData = true
		case "-h", "--help":
			c.printPluginsHelp()
			return 0
		default:
			if strings.HasPrefix(a, "-") {
				return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
			}
			if rawID == "" {
				rawID = strings.TrimSpace(a)
			}
		}
	}
	if rawID == "" {
		return c.fail(1, "missing_argument", "plugin ID is required", "Usage: indirect-code plugins uninstall <id> --yes [--purge-data]")
	}
	if !yes {
		return c.fail(2, "confirmation_required", "uninstalling a plugin requires --yes", fmt.Sprintf("Run: indirect-code plugins uninstall %s --yes", rawID))
	}

	if c.ipc != nil {
		q := ""
		if purgeData {
			q = "?purgeData=true"
		}
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "DELETE", "/v1/plugins/"+url.PathEscape(rawID)+q, nil, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			c.printf("Uninstalled plugin %s (online).\n", rawID)
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	dirID := resolveGlobalPluginDirID(rawID)
	if !plugins.IsValidInstallDir(dirID) {
		return c.fail(1, "invalid_plugin_id", fmt.Sprintf("invalid plugin id %q", rawID), "")
	}
	return c.withOfflineWriteLock(func() int {
		targetDir := filepath.Join(c.paths.RootDir, "plugins", dirID)
		st, err := os.Lstat(targetDir)
		if err != nil {
			return c.fail(1, "plugin_not_found", fmt.Sprintf("plugin %q not found", rawID), "")
		}
		if st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			if err := os.Remove(targetDir); err != nil {
				return c.fail(1, "uninstall_failed", err.Error(), "")
			}
		} else if err := plugins.RemoveDirWithRetry(targetDir); err != nil {
			return c.fail(1, "uninstall_failed", err.Error(), "")
		}
		if purgeData {
			_ = plugins.RemoveDirWithRetry(filepath.Join(c.paths.RootDir, "plugin_data", dirID))
		}
		if secStore, serr := plugins.NewSecretStore(filepath.Join(c.paths.DataDir, "mcp_secrets.json")); serr == nil && secStore != nil {
			_ = secStore.DeleteScope(plugins.SecretScopePlugin(dirID))
		}
		if tokStore, terr := mcp.NewOAuthTokenStore(filepath.Join(c.paths.DataDir, "mcp_oauth_tokens.json")); terr == nil && tokStore != nil {
			prefix := "plugin:" + dirID + ":"
			for srvID := range tokStore.List() {
				if strings.HasPrefix(srvID, prefix) {
					_ = tokStore.Delete(srvID)
				}
			}
		}
		if cfg, lerr := loadDaemonConfig(c.paths.DataDir); lerr == nil && cfg != nil && cfg.Plugins != nil {
			delete(cfg.Plugins, dirID)
			_ = saveDaemonConfig(c.paths.DataDir, cfg)
		}
		if c.jsonMode {
			return c.writeJSON(map[string]any{
				"ok":        true,
				"mode":      "offline",
				"dir":       dirID,
				"uninstalled": true,
			})
		}
		c.printf("Uninstalled plugin %s (offline).\n", dirID)
		return 0
	})
}

func (c *cliContext) runPluginsReload(args []string) int {
	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "POST", "/v1/plugins/reload", map[string]any{}, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			c.println("Reloaded plugins in live daemon.")
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}
	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":     true,
			"mode":   "offline",
			"notice": "daemon is offline; plugins will be loaded on next daemon start",
		})
	}
	c.println("Daemon is offline; plugins will be scanned automatically when the daemon starts.")
	return 0
}

// ============================================================================
// MCP SUBCOMMANDS
// ============================================================================

func (c *cliContext) runMCP(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		c.printMCPHelp()
		return 0
	}
	sub := strings.ToLower(args[0])
	rest := args[1:]
	switch sub {
	case "list", "ls":
		return c.runMCPList(rest)
	case "show", "info":
		return c.runMCPShow(rest)
	case "add":
		return c.runMCPUpsert(rest, false)
	case "update":
		return c.runMCPUpsert(rest, true)
	case "remove", "rm", "delete":
		return c.runMCPRemove(rest)
	case "enable":
		return c.runMCPSetEnabled(rest, true)
	case "disable":
		return c.runMCPSetEnabled(rest, false)
	case "test", "probe":
		return c.runMCPTest(rest)
	case "reload":
		return c.runMCPReload(rest)
	default:
		return c.fail(1, "unknown_subcommand", fmt.Sprintf("unknown mcp subcommand %q", sub), "Run 'indirect-code mcp --help'")
	}
}

func (c *cliContext) printMCPHelp() {
	c.println("Usage: indirect-code mcp <subcommand> [options]")
	c.println("")
	c.println("Subcommands:")
	c.println("  list [--json]                                         List configured MCP servers")
	c.println("  show <id> [--json]                                    Show redacted MCP server config")
	c.println("  add <name> (--url <url> | -- <cmd>...) [options]      Add a global standalone MCP server")
	c.println("      [--env K=V] [--header K=V] [--transport stdio|streamable-http]")
	c.println("      [--disabled] [--allow-loopback] [--allow-private-lan] [--timeout N]")
	c.println("  update <id> [options]                                 Update a global standalone MCP server")
	c.println("  remove <id> --yes [--json]                            Remove a global standalone MCP server")
	c.println("  enable <id> [--json]                                  Enable an MCP server")
	c.println("  disable <id> [--json]                                 Disable an MCP server")
	c.println("  test <id> [--timeout N] [--json]                      Probe an MCP server (even if disabled); exit 2 on auth_needed")
	c.println("  reload [--json]                                       Reload MCP servers in live daemon")
}

type offlineMCPEntry struct {
	ID          string
	Name        string
	Scope       string
	PluginDir   string
	PluginRoot  string
	PluginData  string
	SecretScope string
	Config      plugins.MCPServerConfig
}

func collectOfflineMCPServers(rootDir, dataDir string) []offlineMCPEntry {
	cfg, _ := loadDaemonConfig(dataDir)
	var out []offlineMCPEntry

	// 1. Global standalone <root>/mcp_config.json
	globalPath := filepath.Join(rootDir, "mcp_config.json")
	if raw, err := os.ReadFile(globalPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		if parsed, _ := plugins.ParseMCPConfig(raw, "mcp_config.json", false); parsed != nil {
			keys := make([]string, 0, len(parsed.MCPServers))
			for k := range parsed.MCPServers {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				srv := parsed.MCPServers[k]
				if cfg != nil {
					if ov, ok := cfg.MCPServerOverrides[k]; ok {
						srv = applyMCPServerOverride(srv, ov)
					}
				}
				out = append(out, offlineMCPEntry{
					ID:          k,
					Name:        k,
					Scope:       "global",
					SecretScope: plugins.SecretScopeStandalone(k),
					Config:      srv,
				})
			}
		}
	}

	// 2. Global plugin-bundled MCP servers
	globalPlugins, _ := plugins.LoadDir(filepath.Join(rootDir, "plugins"), plugins.ScopeGlobal)
	for _, pl := range globalPlugins {
		if pl.MCPConfig == nil {
			continue
		}
		keys := make([]string, 0, len(pl.MCPConfig.MCPServers))
		for k := range pl.MCPConfig.MCPServers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			id := makePluginMCPServerID(pl.Scope, "", pl.Dir, k)
			srv := pl.MCPConfig.MCPServers[k]
			if cfg != nil {
				if ov, ok := cfg.MCPServerOverrides[id]; ok {
					srv = applyMCPServerOverride(srv, ov)
				}
			}
			out = append(out, offlineMCPEntry{
				ID:          id,
				Name:        k,
				Scope:       "plugin",
				PluginDir:   pl.Dir,
				PluginRoot:  pl.RootDir,
				PluginData:  filepath.Join(rootDir, "plugin_data", pl.Dir),
				SecretScope: plugins.SecretScopePlugin(pl.Dir),
				Config:      srv,
			})
		}
	}
	return out
}

func redactMCPConfigView(srv plugins.MCPServerConfig) map[string]any {
	out := map[string]any{
		"transport":       srv.Transport(),
		"disabled":        srv.Disabled,
		"defaultEager":    srv.DefaultEager,
		"timeoutSeconds":  srv.TimeoutSeconds,
		"allowLoopback":   srv.AllowLoopback,
		"allowPrivateLAN": srv.AllowPrivateLAN,
	}
	if srv.Command != "" {
		out["command"] = srv.Command
		out["args"] = srv.Args
		if srv.Cwd != "" {
			out["cwd"] = srv.Cwd
		}
	}
	if u := srv.EffectiveURL(); u != "" {
		out["serverUrl"] = redactURLSecrets(u)
	}
	if len(srv.Env) > 0 {
		redEnv := make(map[string]string, len(srv.Env))
		for k, v := range srv.Env {
			if isSensitiveConfigKey(k) {
				redEnv[k] = "[REDACTED]"
			} else {
				redEnv[k] = redactSecretLine(v)
			}
		}
		out["env"] = redEnv
	}
	if len(srv.Headers) > 0 {
		redHdr := make(map[string]string, len(srv.Headers))
		for k := range srv.Headers {
			redHdr[k] = "[REDACTED]"
		}
		out["headers"] = redHdr
	}
	if len(srv.Variables) > 0 {
		vars := make([]string, 0, len(srv.Variables))
		for _, v := range srv.Variables {
			vars = append(vars, v.Name)
		}
		out["variables"] = vars
	}
	return out
}

func (c *cliContext) runMCPList(args []string) int {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			c.printMCPHelp()
			return 0
		}
		return c.fail(1, "unknown_flag", fmt.Sprintf("unknown option %q", a), "")
	}

	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "GET", "/v1/mcps", nil, &resp)
		if err == nil && resp != nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			if list, ok := resp["servers"].([]any); ok {
				if len(list) == 0 {
					c.println("No MCP servers configured.")
					return 0
				}
				for _, item := range list {
					if m, ok := item.(map[string]any); ok {
						c.printf("%-28s %-16s %-10s %v\n", fmt.Sprint(m["id"]), fmt.Sprint(m["transport"]), fmt.Sprint(m["status"]), m["scope"])
					}
				}
				return 0
			}
		} else if err != nil {
			fb, code := c.handleIPCErrorOrFallback(err, true)
			if !fb {
				return code
			}
		}
	}

	servers := collectOfflineMCPServers(c.paths.RootDir, c.paths.DataDir)
	items := make([]map[string]any, 0, len(servers))
	for _, e := range servers {
		status := "enabled"
		if e.Config.Disabled {
			status = "disabled"
		}
		items = append(items, map[string]any{
			"id":        e.ID,
			"name":      e.Name,
			"scope":     e.Scope,
			"pluginDir": e.PluginDir,
			"transport": e.Config.Transport(),
			"enabled":   !e.Config.Disabled,
			"status":    status,
		})
	}
	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":      true,
			"mode":    "offline",
			"servers": items,
		})
	}
	if len(items) == 0 {
		c.println("No MCP servers configured.")
		return 0
	}
	c.printf("%-28s %-16s %-10s %s\n", "ID", "TRANSPORT", "STATUS", "SCOPE")
	for _, it := range items {
		c.printf("%-28s %-16s %-10s %s\n", it["id"], it["transport"], it["status"], it["scope"])
	}
	return 0
}

func (c *cliContext) runMCPShow(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		c.printMCPHelp()
		return 0
	}
	id := strings.TrimSpace(args[0])

	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "GET", "/v1/mcps/"+url.PathEscape(id), nil, &resp)
		if err == nil && resp != nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			b, _ := json.MarshalIndent(resp, "", "  ")
			c.println(string(b))
			return 0
		}
		if err != nil {
			fb, code := c.handleIPCErrorOrFallback(err, true)
			if !fb {
				return code
			}
		}
	}

	for _, e := range collectOfflineMCPServers(c.paths.RootDir, c.paths.DataDir) {
		if e.ID == id || e.Name == id {
			payload := map[string]any{
				"ok":        true,
				"mode":      "offline",
				"id":        e.ID,
				"name":      e.Name,
				"scope":     e.Scope,
				"pluginDir": e.PluginDir,
				"config":    redactMCPConfigView(e.Config),
			}
			if c.jsonMode {
				return c.writeJSON(payload)
			}
			b, _ := json.MarshalIndent(payload, "", "  ")
			c.println(string(b))
			return 0
		}
	}
	return c.fail(1, "mcp_not_found", fmt.Sprintf("MCP server %q not found", id), "Run 'indirect-code mcp list' to list configured servers.")
}

func (c *cliContext) runMCPUpsert(args []string, isUpdate bool) int {
	var (
		name            string
		serverURL       string
		transport       string
		cmdArgs         []string
		envMap          = map[string]string{}
		headersMap      = map[string]string{}
		hasDisabled     bool
		disabled        bool
		hasLoopback     bool
		allowLoopback   bool
		hasPrivateLAN   bool
		allowPrivateLAN bool
		hasTimeout      bool
		timeoutSec      int
		cwd             string
	)

	// Split at `--` first so trailing stdio command flags are preserved verbatim!
	flagPart := args
	for i, a := range args {
		if a == "--" {
			flagPart = args[:i]
			cmdArgs = args[i+1:]
			break
		}
	}

	for i := 0; i < len(flagPart); i++ {
		switch a := flagPart[i]; {
		case a == "-h" || a == "--help":
			c.printMCPHelp()
			return 0
		case a == "--url" && i+1 < len(flagPart):
			i++
			serverURL = strings.TrimSpace(flagPart[i])
		case strings.HasPrefix(a, "--url="):
			serverURL = strings.TrimSpace(strings.TrimPrefix(a, "--url="))
		case a == "--transport" && i+1 < len(flagPart):
			i++
			transport = strings.ToLower(strings.TrimSpace(flagPart[i]))
		case strings.HasPrefix(a, "--transport="):
			transport = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(a, "--transport=")))
		case a == "--cwd" && i+1 < len(flagPart):
			i++
			cwd = strings.TrimSpace(flagPart[i])
		case strings.HasPrefix(a, "--cwd="):
			cwd = strings.TrimSpace(strings.TrimPrefix(a, "--cwd="))
		case a == "--env" && i+1 < len(flagPart):
			i++
			k, v, ok := strings.Cut(flagPart[i], "=")
			if !ok || strings.TrimSpace(k) == "" {
				return c.fail(1, "invalid_flag", fmt.Sprintf("--env %q must be KEY=VALUE", flagPart[i]), "")
			}
			envMap[strings.TrimSpace(k)] = v
		case strings.HasPrefix(a, "--env="):
			kv := strings.TrimPrefix(a, "--env=")
			k, v, ok := strings.Cut(kv, "=")
			if !ok || strings.TrimSpace(k) == "" {
				return c.fail(1, "invalid_flag", fmt.Sprintf("--env=%q must be KEY=VALUE", kv), "")
			}
			envMap[strings.TrimSpace(k)] = v
		case a == "--header" && i+1 < len(flagPart):
			i++
			k, v, ok := strings.Cut(flagPart[i], "=")
			if !ok || strings.TrimSpace(k) == "" {
				return c.fail(1, "invalid_flag", fmt.Sprintf("--header %q must be KEY=VALUE", flagPart[i]), "")
			}
			headersMap[strings.TrimSpace(k)] = v
		case strings.HasPrefix(a, "--header="):
			kv := strings.TrimPrefix(a, "--header=")
			k, v, ok := strings.Cut(kv, "=")
			if !ok || strings.TrimSpace(k) == "" {
				return c.fail(1, "invalid_flag", fmt.Sprintf("--header=%q must be KEY=VALUE", kv), "")
			}
			headersMap[strings.TrimSpace(k)] = v
		case a == "--disabled":
			hasDisabled = true
			disabled = true
		case a == "--enabled":
			hasDisabled = true
			disabled = false
		case a == "--allow-loopback":
			hasLoopback = true
			allowLoopback = true
		case a == "--allow-private-lan":
			hasPrivateLAN = true
			allowPrivateLAN = true
		case a == "--timeout" && i+1 < len(flagPart):
			i++
			n, err := strconv.Atoi(flagPart[i])
			if err != nil || n < 0 {
				return c.fail(1, "invalid_flag", "--timeout must be a non-negative integer", "")
			}
			hasTimeout = true
			timeoutSec = n
		case strings.HasPrefix(a, "--timeout="):
			n, err := strconv.Atoi(strings.TrimPrefix(a, "--timeout="))
			if err != nil || n < 0 {
				return c.fail(1, "invalid_flag", "--timeout must be a non-negative integer", "")
			}
			hasTimeout = true
			timeoutSec = n
		case strings.HasPrefix(a, "-"):
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "Pass stdio command arguments after '--'.")
		default:
			if name == "" {
				name = strings.TrimSpace(a)
			} else {
				return c.fail(1, "unexpected_argument", fmt.Sprintf("unexpected argument %q (use '-- <cmd>...' for stdio commands)", a), "")
			}
		}
	}

	if name == "" {
		return c.fail(1, "missing_argument", "MCP server name is required", "Usage: indirect-code mcp add <name> (--url <url> | -- <cmd>...)")
	}
	if !cliMCPServerKeyRe.MatchString(name) {
		return c.fail(1, "invalid_server_name", fmt.Sprintf("invalid MCP server name %q (must match ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$)", name), "")
	}

	// Reject legacy SSE transport explicitly.
	if transport == "sse" || transport == "http-sse" {
		return c.fail(1, "legacy_sse_unsupported", mcp.ErrLegacySSEUnsupported.Error(), "Use --url with a Streamable HTTP endpoint or bridge via stdio: -- npx -y mcp-remote <url>.")
	}
	if transport != "" && transport != "stdio" && transport != "streamable-http" && transport != "http" {
		return c.fail(1, "invalid_transport", fmt.Sprintf("unsupported --transport %q (expected stdio or streamable-http)", transport), "")
	}

	// Validate dangerous env injection vars before doing anything.
	if badEnv := findDangerousMCPEnvKeys(envMap); len(badEnv) > 0 {
		return c.fail(1, "dangerous_env", fmt.Sprintf("refusing dangerous env injection variable(s): %s", strings.Join(badEnv, ", ")), "Remove dynamic-linker/shell injection variables and retry.")
	}

	hasURL := serverURL != ""
	hasCmd := len(cmdArgs) > 0
	if hasURL && hasCmd {
		return c.fail(1, "ambiguous_transport", "cannot specify both --url and '-- <cmd>...'", "Choose either Streamable HTTP (--url) or stdio (-- <cmd>...).")
	}
	if !isUpdate && !hasURL && !hasCmd {
		return c.fail(1, "missing_transport", "must specify either --url <url> or '-- <cmd>...'", "Example: indirect-code mcp add docs --url https://mcp.example.com/mcp")
	}
	if hasURL {
		if transport == "stdio" {
			return c.fail(1, "transport_mismatch", "--transport stdio cannot be combined with --url", "")
		}
		u, err := url.Parse(serverURL)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return c.fail(1, "invalid_url", fmt.Sprintf("invalid MCP server URL %q (expected http:// or https:// with host)", redactURLSecrets(serverURL)), "")
		}
	}
	if hasCmd && (transport == "streamable-http" || transport == "http") {
		return c.fail(1, "transport_mismatch", "--transport streamable-http cannot be combined with '-- <cmd>...'", "")
	}

	buildPatchMap := func() map[string]any {
		cfgObj := map[string]any{}
		if hasURL {
			cfgObj["serverUrl"] = serverURL
		}
		if hasCmd {
			cfgObj["command"] = cmdArgs[0]
			if len(cmdArgs) > 1 {
				cfgObj["args"] = cmdArgs[1:]
			} else {
				cfgObj["args"] = []string{}
			}
		}
		if cwd != "" {
			cfgObj["cwd"] = cwd
		}
		if len(envMap) > 0 {
			cfgObj["env"] = envMap
		}
		if len(headersMap) > 0 {
			cfgObj["headers"] = headersMap
		}
		if hasDisabled {
			cfgObj["disabled"] = disabled
		}
		if hasLoopback {
			cfgObj["allowLoopback"] = allowLoopback
		}
		if hasPrivateLAN {
			cfgObj["allowPrivateLAN"] = allowPrivateLAN
		}
		if hasTimeout {
			cfgObj["timeoutSeconds"] = timeoutSec
		}
		return cfgObj
	}

	if c.ipc != nil {
		cfgPatch := buildPatchMap()
		reqBody := map[string]any{
			"serverName": name,
			"name":       name,
			"scope":      "global",
			"config":     cfgPatch,
		}
		method := "POST"
		endpoint := "/v1/mcps"
		if isUpdate {
			method = "PATCH"
			endpoint = "/v1/mcps/" + url.PathEscape(name)
		} else {
			reqBody["createOnly"] = true
		}
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), method, endpoint, reqBody, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			verb := "Added"
			if isUpdate {
				verb = "Updated"
			}
			c.printf("%s MCP server %q (online).\n", verb, name)
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	return c.withOfflineWriteLock(func() int {
		cfgPath := filepath.Join(c.paths.RootDir, "mcp_config.json")
		err := mutateStandaloneMCPConfigFile(cfgPath, func(doc *plugins.MCPConfig) error {
			if doc.MCPServers == nil {
				doc.MCPServers = map[string]plugins.MCPServerConfig{}
			}
			existing, exists := doc.MCPServers[name]
			if !isUpdate && exists {
				return fmt.Errorf("MCP server %q already exists (use 'indirect-code mcp update %s')", name, name)
			}
			if isUpdate && !exists {
				return fmt.Errorf("MCP server %q not found in mcp_config.json", name)
			}

			srv := existing
			if hasURL {
				srv.Command = ""
				srv.Args = nil
				srv.ServerURL = serverURL
				srv.URL = ""
			}
			if hasCmd {
				srv.ServerURL = ""
				srv.URL = ""
				srv.Command = cmdArgs[0]
				if len(cmdArgs) > 1 {
					srv.Args = append([]string(nil), cmdArgs[1:]...)
				} else {
					srv.Args = nil
				}
			}
			if cwd != "" {
				srv.Cwd = cwd
			}
			if len(envMap) > 0 {
				if srv.Env == nil {
					srv.Env = map[string]string{}
				}
				for k, v := range envMap {
					srv.Env[k] = v
				}
			}
			if len(headersMap) > 0 {
				if srv.Headers == nil {
					srv.Headers = map[string]string{}
				}
				for k, v := range headersMap {
					srv.Headers[k] = v
				}
			}
			if hasDisabled {
				srv.Disabled = disabled
			}
			if hasLoopback {
				srv.AllowLoopback = allowLoopback
			}
			if hasPrivateLAN {
				srv.AllowPrivateLAN = allowPrivateLAN
			}
			if hasTimeout {
				srv.TimeoutSeconds = timeoutSec
			}

			// Validate through native ParseMCPConfig before persisting.
			wrapper, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{name: srv}})
			_, findings := plugins.ParseMCPConfig(wrapper, "mcp_config.json", false)
			if plugins.HasErrorFindings(findings) {
				for _, f := range findings {
					if f.Severity == plugins.SeverityError {
						return errors.New(f.Message)
					}
				}
			}
			doc.MCPServers[name] = srv
			return nil
		})
		if err != nil {
			return c.fail(1, "mcp_save_failed", err.Error(), "")
		}

		verb := "Added"
		if isUpdate {
			verb = "Updated"
		}
		if c.jsonMode {
			return c.writeJSON(map[string]any{
				"ok":      true,
				"mode":    "offline",
				"id":      name,
				"updated": isUpdate,
			})
		}
		c.printf("%s MCP server %q (offline).\n", verb, name)
		return 0
	})
}

func (c *cliContext) runMCPRemove(args []string) int {
	var (
		id  string
		yes bool
	)
	for _, a := range args {
		switch a {
		case "--yes", "-y":
			yes = true
		case "-h", "--help":
			c.printMCPHelp()
			return 0
		default:
			if strings.HasPrefix(a, "-") {
				return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
			}
			if id == "" {
				id = strings.TrimSpace(a)
			}
		}
	}
	if id == "" {
		return c.fail(1, "missing_argument", "MCP server ID is required", "Usage: indirect-code mcp remove <id> --yes")
	}
	if !yes {
		return c.fail(2, "confirmation_required", "removing an MCP server requires --yes", fmt.Sprintf("Run: indirect-code mcp remove %s --yes", id))
	}

	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "DELETE", "/v1/mcps/"+url.PathEscape(id), nil, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			c.printf("Removed MCP server %q (online).\n", id)
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	return c.withOfflineWriteLock(func() int {
		cfgPath := filepath.Join(c.paths.RootDir, "mcp_config.json")
		err := mutateStandaloneMCPConfigFile(cfgPath, func(doc *plugins.MCPConfig) error {
			if doc.MCPServers == nil {
				return fmt.Errorf("MCP server %q not found", id)
			}
			if _, ok := doc.MCPServers[id]; !ok {
				return fmt.Errorf("MCP server %q not found in global mcp_config.json", id)
			}
			delete(doc.MCPServers, id)
			return nil
		})
		if err != nil {
			return c.fail(1, "mcp_remove_failed", err.Error(), "")
		}
		if secStore, serr := plugins.NewSecretStore(filepath.Join(c.paths.DataDir, "mcp_secrets.json")); serr == nil && secStore != nil {
			_ = secStore.DeleteScope(plugins.SecretScopeStandalone(id))
		}
		if tokStore, terr := mcp.NewOAuthTokenStore(filepath.Join(c.paths.DataDir, "mcp_oauth_tokens.json")); terr == nil && tokStore != nil {
			_ = tokStore.Delete(id)
		}
		if cfg, lerr := loadDaemonConfig(c.paths.DataDir); lerr == nil && cfg != nil && cfg.MCPServerOverrides != nil {
			delete(cfg.MCPServerOverrides, id)
			_ = saveDaemonConfig(c.paths.DataDir, cfg)
		}
		if c.jsonMode {
			return c.writeJSON(map[string]any{"ok": true, "mode": "offline", "id": id, "removed": true})
		}
		c.printf("Removed MCP server %q (offline).\n", id)
		return 0
	})
}

func (c *cliContext) runMCPSetEnabled(args []string, enabled bool) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		c.printMCPHelp()
		return 0
	}
	id := strings.TrimSpace(args[0])
	action := "enable"
	if !enabled {
		action = "disable"
	}

	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "POST", "/v1/mcps/"+url.PathEscape(id)+"/"+action, map[string]any{"enabled": enabled}, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			c.printf("MCP server %q %sd (online).\n", id, action)
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	return c.withOfflineWriteLock(func() int {
		// Try global standalone mcp_config.json first.
		cfgPath := filepath.Join(c.paths.RootDir, "mcp_config.json")
		updatedStandalone := false
		if existing, rerr := readExistingStandaloneMCPConfig(cfgPath); rerr == nil && existing != nil {
			if _, ok := existing.MCPServers[id]; ok {
				if merr := mutateStandaloneMCPConfigFile(cfgPath, func(doc *plugins.MCPConfig) error {
					srv := doc.MCPServers[id]
					srv.Disabled = !enabled
					doc.MCPServers[id] = srv
					return nil
				}); merr != nil {
					return c.fail(1, "mcp_update_failed", merr.Error(), "")
				}
				updatedStandalone = true
			}
		}

		// Also update/clear MCPServerOverrides in config.json (needed for plugin MCPs).
		if !updatedStandalone {
			found := false
			for _, e := range collectOfflineMCPServers(c.paths.RootDir, c.paths.DataDir) {
				if e.ID == id {
					found = true
					break
				}
			}
			if !found {
				return c.fail(1, "mcp_not_found", fmt.Sprintf("MCP server %q not found", id), "")
			}
		}
		if cfg, lerr := loadDaemonConfig(c.paths.DataDir); lerr == nil && cfg != nil {
			if updatedStandalone {
				if cfg.MCPServerOverrides != nil {
					if ov, ok := cfg.MCPServerOverrides[id]; ok {
						ov.Disabled = nil
						if ov.EnabledTools == nil && ov.DisabledTools == nil && len(ov.Tools) == 0 {
							delete(cfg.MCPServerOverrides, id)
						} else {
							cfg.MCPServerOverrides[id] = ov
						}
						_ = saveDaemonConfig(c.paths.DataDir, cfg)
					}
				}
			} else {
				if cfg.MCPServerOverrides == nil {
					cfg.MCPServerOverrides = map[string]MCPServerPolicyOverride{}
				}
				ov := cfg.MCPServerOverrides[id]
				dis := !enabled
				ov.Disabled = &dis
				cfg.MCPServerOverrides[id] = ov
				if err := saveDaemonConfig(c.paths.DataDir, cfg); err != nil {
					return c.fail(1, "config_save_failed", err.Error(), "")
				}
			}
		}

		if c.jsonMode {
			return c.writeJSON(map[string]any{"ok": true, "mode": "offline", "id": id, "enabled": enabled})
		}
		c.printf("MCP server %q %sd (offline).\n", id, action)
		return 0
	})
}

func (c *cliContext) runMCPTest(args []string) int {
	var (
		id         string
		timeoutSec = 15
	)
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--timeout" && i+1 < len(args):
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n <= 0 {
				return c.fail(1, "invalid_flag", "--timeout must be a positive integer", "")
			}
			timeoutSec = n
		case strings.HasPrefix(a, "--timeout="):
			n, err := strconv.Atoi(strings.TrimPrefix(a, "--timeout="))
			if err != nil || n <= 0 {
				return c.fail(1, "invalid_flag", "--timeout must be a positive integer", "")
			}
			timeoutSec = n
		case a == "-h" || a == "--help":
			c.printMCPHelp()
			return 0
		case strings.HasPrefix(a, "-"):
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
		default:
			if id == "" {
				id = strings.TrimSpace(a)
			}
		}
	}
	if id == "" {
		return c.fail(1, "missing_argument", "MCP server ID is required", "Usage: indirect-code mcp test <id> [--timeout N] [--json]")
	}

	if c.ipc != nil {
		cl := *c.ipc
		cl.timeout = time.Duration(timeoutSec+10) * time.Second
		var resp map[string]any
		err := cl.doJSON(context.Background(), "POST", "/v1/mcps/"+url.PathEscape(id)+"/test", map[string]any{
			"timeoutSeconds": timeoutSec,
		}, &resp)
		if err == nil && resp != nil {
			status := strings.ToLower(fmt.Sprint(resp["status"]))
			exitCode := 0
			if okVal, hasOK := resp["ok"].(bool); hasOK && !okVal {
				exitCode = 1
			}
			if status == "auth_needed" || status == "setup_needed" {
				exitCode = 2
			}
			if ec, ok := resp["exitCode"].(float64); ok && int(ec) != 0 {
				exitCode = int(ec)
			}
			if c.jsonMode {
				if code := c.writeJSON(resp); code != 0 {
					return code
				}
				return exitCode
			}
			c.printf("MCP test %s: status=%s latency=%vms tools=%v\n", id, status, resp["latencyMs"], resp["toolCount"])
			if ns, ok := resp["nextStep"].(string); ok && ns != "" {
				c.printf("Next: %s\n", ns)
			}
			return exitCode
		}
		if err != nil {
			fb, code := c.handleIPCErrorOrFallback(err, true)
			if !fb {
				return code
			}
		}
	}

	// Offline direct probe (works even for disabled servers!).
	var found *offlineMCPEntry
	for _, e := range collectOfflineMCPServers(c.paths.RootDir, c.paths.DataDir) {
		if e.ID == id || e.Name == id {
			cp := e
			found = &cp
			break
		}
	}
	if found == nil {
		return c.fail(1, "mcp_not_found", fmt.Sprintf("MCP server %q not found", id), "Run 'indirect-code mcp list' to see configured servers.")
	}

	secStore, _ := plugins.NewSecretStore(filepath.Join(c.paths.DataDir, "mcp_secrets.json"))
	vars := map[string]string{}
	if secStore != nil {
		vars = secStore.GetScope(found.SecretScope)
	}
	var missing []string
	for _, v := range found.Config.Variables {
		if vars[v.Name] == "" {
			missing = append(missing, v.Name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return c.fail(2, "setup_needed", fmt.Sprintf("MCP server %q is missing required variable(s): %s", found.ID, strings.Join(missing, ", ")), "Configure variables via 'indirect-code plugins set-var' or the Indirect Code dashboard.")
	}

	cfg, _ := loadDaemonConfig(c.paths.DataDir)
	var insecureTLS bool
	var httpProxy string
	if cfg != nil {
		insecureTLS = cfg.Settings.Insecure
		httpProxy = cfg.Settings.HTTPProxy
	}
	redactor := buildOfflineRedactor(c.paths.RootDir)
	redactFn := func(s string) string {
		if redactor != nil {
			s = redactor.Redact(s)
		}
		return redactSecretLine(s)
	}

	allowPluginPaths := found.Scope == "plugin"
	var transport mcp.Transport
	switch found.Config.Transport() {
	case "stdio":
		if badEnv := findDangerousMCPEnvKeys(found.Config.Env); len(badEnv) > 0 {
			return c.fail(1, "dangerous_env", fmt.Sprintf("refusing to spawn MCP server %q with disallowed env var(s): %s", found.ID, strings.Join(badEnv, ", ")), "")
		}
		transport = mcp.NewStdioTransport(mcp.StdioConfig{
			ServerID:       found.ID,
			Command:        found.Config.Command,
			Args:           found.Config.Args,
			Env:            found.Config.Env,
			Cwd:            found.Config.Cwd,
			PluginRoot:     found.PluginRoot,
			PluginData:     found.PluginData,
			Variables:      vars,
			IsPlugin:       allowPluginPaths,
			PIDDir:         filepath.Join(c.paths.RootDir, "mcp_pids"),
			Redact:         redactFn,
			TimeoutSeconds: timeoutSec,
		})
	case "streamable-http":
		expandedURL := mcp.ExpandVariables(found.Config.EffectiveURL(), vars, found.PluginRoot, found.PluginData, false)
		expandedHdrs := make(map[string]string, len(found.Config.Headers))
		for k, v := range found.Config.Headers {
			expandedHdrs[k] = mcp.ExpandVariables(v, vars, found.PluginRoot, found.PluginData, false)
		}
		tokStore, _ := mcp.NewOAuthTokenStore(filepath.Join(c.paths.DataDir, "mcp_oauth_tokens.json"))
		var tokProvider func(context.Context) (string, error)
		if tokStore != nil {
			tokProvider = func(_ context.Context) (string, error) {
				if rec, ok := tokStore.Get(found.ID); ok && rec.AccessToken != "" {
					return rec.AccessToken, nil
				}
				return "", nil
			}
		}
		transport = mcp.NewHTTPTransport(mcp.HTTPConfig{
			ServerID:        found.ID,
			URL:             expandedURL,
			Headers:         expandedHdrs,
			AllowLoopback:   found.Config.AllowLoopback,
			AllowPrivateLAN: found.Config.AllowPrivateLAN,
			InsecureTLS:     insecureTLS,
			HTTPProxy:       httpProxy,
			TokenProvider:   tokProvider,
			Redact:          redactFn,
			TimeoutSeconds:  timeoutSec,
		})
	default:
		return c.fail(1, "invalid_transport", fmt.Sprintf("MCP server %q has invalid transport configuration", found.ID), "")
	}

	client := mcp.NewClient(transport, mcp.ClientOptions{
		ClientInfo:     mcp.ClientInfo{Name: "indirect-code-cli", Version: effectiveCLIVersion()},
		TimeoutSeconds: timeoutSec,
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSec)*time.Second)
	defer cancel()
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = client.Close(closeCtx)
		closeCancel()
	}()

	start := time.Now()
	initRes, err := client.Initialize(ctx)
	if err != nil {
		if errors.Is(err, mcp.ErrUnauthorized) {
			return c.fail(2, "auth_needed", fmt.Sprintf("MCP server %q requires OAuth authentication", found.ID), "Complete browser sign-in in the Indirect Code dashboard (Plugins & MCP -> Sign in).")
		}
		return c.fail(1, "mcp_connect_failed", redactFn(err.Error()), "Verify command/URL, network access, and server logs.")
	}
	toolsList, err := client.ListTools(ctx)
	latencyMs := time.Since(start).Milliseconds()
	if err != nil {
		if errors.Is(err, mcp.ErrUnauthorized) {
			return c.fail(2, "auth_needed", fmt.Sprintf("MCP server %q requires OAuth authentication", found.ID), "Complete browser sign-in in the Indirect Code dashboard (Plugins & MCP -> Sign in).")
		}
		return c.fail(1, "mcp_list_tools_failed", redactFn(err.Error()), "")
	}

	toolSummaries := make([]map[string]any, 0, len(toolsList))
	for _, t := range toolsList {
		toolSummaries = append(toolSummaries, map[string]any{
			"name":        t.Name,
			"description": t.Description,
		})
	}
	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":         true,
			"mode":       "offline",
			"serverId":   found.ID,
			"status":     "connected",
			"disabled":   found.Config.Disabled,
			"serverInfo": initRes.ServerInfo,
			"latencyMs":  latencyMs,
			"toolCount":  len(toolsList),
			"tools":      toolSummaries,
		})
	}
	c.printf("MCP test OK: %s (%s %s) — %d tool(s) in %dms\n", found.ID, initRes.ServerInfo.Name, initRes.ServerInfo.Version, len(toolsList), latencyMs)
	for _, t := range toolsList {
		c.printf("  - %s: %s\n", t.Name, t.Description)
	}
	return 0
}

func (c *cliContext) runMCPReload(args []string) int {
	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "POST", "/v1/mcps/reload", map[string]any{}, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			c.println("Reloaded MCP servers in live daemon.")
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}
	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":     true,
			"mode":   "offline",
			"notice": "daemon is offline; MCP servers will connect on next daemon start",
		})
	}
	c.println("Daemon is offline; MCP servers will reconcile when the daemon starts.")
	return 0
}

// ============================================================================
// SKILLS SUBCOMMANDS
// ============================================================================

func (c *cliContext) runSkills(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		c.printSkillsHelp()
		return 0
	}
	sub := strings.ToLower(args[0])
	rest := args[1:]
	switch sub {
	case "list", "ls":
		return c.runSkillsList(rest)
	case "show", "info":
		return c.runSkillsShow(rest)
	case "builtin":
		return c.runSkillsBuiltin(rest)
	case "validate":
		return c.runSkillsValidate(rest)
	case "create", "upsert":
		return c.runSkillsCreate(rest)
	case "delete", "rm":
		return c.runSkillsDelete(rest)
	case "reload":
		return c.runSkillsReload(rest)
	default:
		return c.fail(1, "unknown_subcommand", fmt.Sprintf("unknown skills subcommand %q", sub), "Run 'indirect-code skills --help'")
	}
}

func (c *cliContext) printSkillsHelp() {
	c.println("Usage: indirect-code skills <subcommand> [options]")
	c.println("")
	c.println("Subcommands:")
	c.println("  list [--errors-only] [--json]                        List loaded skills and load errors")
	c.println("  show <name> [--json]                                 Show parsed skill metadata and prompt body")
	c.println("  builtin <name> [--json]                              Print exact embedded builtin .js source")
	c.println("  validate <file> [--stem STEM] [--json]               Validate a skill .js file in the QuickJS sandbox")
	c.println("  create <stem> (--file <path> | --stdin) [--overwrite] Create or update a standalone skill after QuickJS validation")
	c.println("  delete <stem> --yes [--json]                         Delete a standalone user skill (refuses builtins)")
	c.println("  reload [--json]                                      Reload skills in live daemon")
}

func (c *cliContext) runSkillsList(args []string) int {
	errorsOnly := false
	for _, a := range args {
		switch a {
		case "--errors-only":
			errorsOnly = true
		case "-h", "--help":
			c.printSkillsHelp()
			return 0
		default:
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
		}
	}

	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "GET", "/v1/skills", nil, &resp)
		if err == nil && resp != nil {
			if errorsOnly {
				skillErrs, _ := resp["skillErrors"].([]any)
				if skillErrs == nil {
					skillErrs = []any{}
				}
				if c.jsonMode {
					return c.writeJSON(map[string]any{"ok": true, "mode": "online", "errors": skillErrs})
				}
				if len(skillErrs) == 0 {
					c.println("No skill load errors.")
					return 0
				}
				for _, item := range skillErrs {
					if m, ok := item.(map[string]any); ok {
						c.printf("ERROR %v: %v\n", m["file"], m["error"])
					} else {
						c.printf("ERROR %v\n", item)
					}
				}
				return 0
			}
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			b, _ := json.MarshalIndent(resp, "", "  ")
			c.println(string(b))
			return 0
		}
		if err != nil {
			fb, code := c.handleIPCErrorOrFallback(err, true)
			if !fb {
				return code
			}
		}
	}

	builtins, _ := builtinSkills()
	sDir := skillsDir(c.paths.DataDir)
	diskSkills, loadErrs := skills.LoadWithModules(sDir, builtinSkillSources())
	cfg, _ := loadDaemonConfig(c.paths.DataDir)
	disabledMask := map[string]bool{}
	if cfg != nil && cfg.DisabledSkills != nil {
		disabledMask = cfg.DisabledSkills
	}

	var skillErrors []map[string]any
	for _, e := range loadErrs {
		msg := sanitizeSkillErrorPath(e.Error(), sDir)
		stem, file, _ := parseSkillFileError(msg)
		skillErrors = append(skillErrors, map[string]any{
			"stem":  stem,
			"file":  file,
			"error": msg,
		})
	}

	type entry struct {
		Name        string `json:"name"`
		Stem        string `json:"stem"`
		Source      string `json:"source"`
		Mode        string `json:"mode,omitempty"`
		Usable      string `json:"usable"`
		Base        bool   `json:"base,omitempty"`
		Enabled     bool   `json:"enabled"`
		Description string `json:"description"`
	}
	var list []entry
	for _, sk := range builtins {
		list = append(list, entry{
			Name:        sk.Name,
			Stem:        skills.ModuleStem(sk.Path),
			Source:      "builtin",
			Mode:        sk.Mode,
			Usable:      sk.Usable,
			Base:        sk.Base,
			Enabled:     true,
			Description: sk.Description,
		})
	}
	for name, sk := range diskSkills {
		if _, isBuiltin := builtins[name]; isBuiltin {
			skillErrors = append(skillErrors, map[string]any{
				"stem":  skills.ModuleStem(sk.Path),
				"file":  "skills/" + filepath.Base(sk.Path),
				"error": fmt.Sprintf("skill %s: name %q is reserved by a builtin skill; the user skill is ignored", filepath.Base(sk.Path), name),
			})
			continue
		}
		list = append(list, entry{
			Name:        sk.Name,
			Stem:        skills.ModuleStem(sk.Path),
			Source:      "global",
			Mode:        sk.Mode,
			Usable:      sk.Usable,
			Base:        sk.Base,
			Enabled:     !disabledMask[name],
			Description: sk.Description,
		})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })

	if c.jsonMode {
		payload := map[string]any{
			"ok":     true,
			"mode":   "offline",
			"errors": skillErrors,
		}
		if !errorsOnly {
			payload["skills"] = list
		}
		return c.writeJSON(payload)
	}
	if errorsOnly {
		if len(skillErrors) == 0 {
			c.println("No skill load errors.")
			return 0
		}
		for _, se := range skillErrors {
			c.printf("ERROR %s: %s\n", se["file"], se["error"])
		}
		return 0
	}
	c.printf("%-24s %-9s %-8s %-7s %s\n", "NAME", "SOURCE", "MODE", "USABLE", "DESCRIPTION")
	for _, it := range list {
		mode := it.Mode
		if mode == "" {
			mode = "any"
		}
		c.printf("%-24s %-9s %-8s %-7s %s\n", it.Name, it.Source, mode, it.Usable, it.Description)
	}
	if len(skillErrors) > 0 {
		c.println("")
		c.printf("Load errors (%d):\n", len(skillErrors))
		for _, se := range skillErrors {
			c.printf("  - %s\n", se["error"])
		}
	}
	return 0
}

func (c *cliContext) runSkillsShow(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		c.printSkillsHelp()
		return 0
	}
	name := strings.TrimSpace(args[0])
	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "GET", "/v1/skills/"+url.PathEscape(name), nil, &resp)
		if err == nil && resp != nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			b, _ := json.MarshalIndent(resp, "", "  ")
			c.println(string(b))
			return 0
		}
		if err != nil {
			fb, code := c.handleIPCErrorOrFallback(err, true)
			if !fb {
				return code
			}
		}
	}

	builtins, _ := builtinSkills()
	if sk, ok := builtins[name]; ok {
		src, _ := builtinSkillSourceByName(sk.Name)
		payload := map[string]any{"ok": true, "source": "builtin", "skill": sk, "js": string(src.Data)}
		if c.jsonMode {
			return c.writeJSON(payload)
		}
		b, _ := json.MarshalIndent(sk, "", "  ")
		c.println(string(b))
		return 0
	}
	sDir := skillsDir(c.paths.DataDir)
	diskSkills, _ := skills.LoadWithModules(sDir, builtinSkillSources())
	for k, sk := range diskSkills {
		if k == name || strings.EqualFold(skills.ModuleStem(sk.Path), name) {
			raw, _ := os.ReadFile(sk.Path)
			payload := map[string]any{"ok": true, "source": "global", "skill": sk, "js": string(raw)}
			if c.jsonMode {
				return c.writeJSON(payload)
			}
			b, _ := json.MarshalIndent(sk, "", "  ")
			c.println(string(b))
			return 0
		}
	}
	return c.fail(1, "skill_not_found", fmt.Sprintf("skill %q not found", name), "Run 'indirect-code skills list' to inspect available skills.")
}

func (c *cliContext) runSkillsBuiltin(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		c.printSkillsHelp()
		return 0
	}
	name := strings.TrimSpace(args[0])
	src, ok := builtinSkillSourceByName(name)
	if !ok {
		src, ok = builtinSkillSourceByStem(name)
	}
	if !ok {
		var stems []string
		for _, s := range builtinSkillSources() {
			stems = append(stems, skills.ModuleStem(s.Path))
		}
		sort.Strings(stems)
		return c.fail(1, "builtin_not_found", fmt.Sprintf("built-in skill %q not found", name), "Available built-ins: "+strings.Join(stems, ", "))
	}
	stem := skills.ModuleStem(src.Path)
	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":     true,
			"name":   name,
			"stem":   stem,
			"path":   src.Path,
			"source": string(src.Data),
		})
	}
	c.writeRaw(src.Data)
	if len(src.Data) > 0 && src.Data[len(src.Data)-1] != '\n' {
		c.println("")
	}
	return 0
}

func validateSkillSourceOffline(skillsDirPath, stem, source string) (*skills.Skill, []string, []string, []string) {
	var errs []string
	if err := validateSkillStem(stem); err != nil {
		errs = append(errs, err.Error())
	}
	if !utf8.ValidString(source) {
		errs = append(errs, "skill source must be valid UTF-8")
	}
	if len(source) > skillMaxSourceBytes {
		errs = append(errs, fmt.Sprintf("skill source is too large (%d bytes, max %d bytes)", len(source), skillMaxSourceBytes))
	}
	if len(errs) > 0 {
		return nil, nil, []string{}, errs
	}

	existing := collectExistingSkillModules(skillsDirPath, stem)
	sk, imports, err := skills.ValidateSourceWithTimeout(stem, source, existing, skillValidateTimeout)
	if err != nil {
		return nil, nil, []string{}, []string{err.Error()}
	}
	if strings.Contains(sk.Name, ":") {
		errs = append(errs, fmt.Sprintf("skill name %q cannot contain ':' (reserved for plugin namespaces)", sk.Name))
	}
	if isReservedBuiltinName(sk.Name) {
		errs = append(errs, fmt.Sprintf("skill name %q is reserved by a built-in skill", sk.Name))
	}
	warnings := computeSkillWarnings(sk)
	if len(errs) > 0 {
		return nil, nil, warnings, errs
	}
	return sk, imports, warnings, nil
}

func (c *cliContext) runSkillsValidate(args []string) int {
	var (
		filePath string
		stem     string
	)
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--stem" && i+1 < len(args):
			i++
			stem = strings.TrimSpace(args[i])
		case strings.HasPrefix(a, "--stem="):
			stem = strings.TrimSpace(strings.TrimPrefix(a, "--stem="))
		case a == "-h" || a == "--help":
			c.printSkillsHelp()
			return 0
		case strings.HasPrefix(a, "-"):
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
		default:
			if filePath == "" {
				filePath = a
			}
		}
	}
	if filePath == "" {
		return c.fail(1, "missing_argument", "skill .js file path is required", "Usage: indirect-code skills validate <file> [--stem STEM] [--json]")
	}
	resolved := resolvePath(filePath)
	source, err := readRegularFileBounded(resolved, skillMaxSourceBytes)
	if err != nil {
		return c.fail(1, "read_failed", fmt.Sprintf("cannot read %s: %v", filePath, err), "")
	}
	if stem == "" {
		stem = skills.ModuleStem(resolved)
	}
	sk, imports, warnings, errs := validateSkillSourceOffline(skillsDir(c.paths.DataDir), stem, source)
	ok := len(errs) == 0
	if c.jsonMode {
		payload := map[string]any{
			"ok":       ok,
			"valid":    ok,
			"stem":     stem,
			"file":     filePath,
			"errors":   errs,
			"warnings": warnings,
		}
		if sk != nil {
			payload["skill"] = skillPreviewPayload(sk, imports)
		}
		if code := c.writeJSON(payload); code != 0 {
			return code
		}
		if !ok {
			return 1
		}
		return 0
	}
	if ok {
		c.printf("Skill valid: %s (name=%q, usable=%s, mode=%s)\n", filePath, sk.Name, sk.Usable, sk.Mode)
		for _, w := range warnings {
			c.printf("  WARNING: %s\n", w)
		}
		return 0
	}
	c.printf("Skill validation FAILED (%s):\n", filePath)
	for _, e := range errs {
		c.printf("  ERROR: %s\n", e)
	}
	return 1
}

func (c *cliContext) runSkillsCreate(args []string) int {
	var (
		stem      string
		filePath  string
		fromStdin bool
		overwrite bool
	)
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--file" && i+1 < len(args):
			i++
			filePath = args[i]
		case strings.HasPrefix(a, "--file="):
			filePath = strings.TrimPrefix(a, "--file=")
		case a == "--stdin":
			fromStdin = true
		case a == "--overwrite":
			overwrite = true
		case a == "-h" || a == "--help":
			c.printSkillsHelp()
			return 0
		case strings.HasPrefix(a, "-"):
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
		default:
			if stem == "" {
				stem = strings.TrimSpace(a)
			}
		}
	}
	if stem == "" {
		return c.fail(1, "missing_argument", "skill stem is required", "Usage: indirect-code skills create <stem> (--file <path> | --stdin)")
	}
	if filePath != "" && fromStdin {
		return c.fail(1, "ambiguous_input", "cannot specify both --file and --stdin", "")
	}
	if filePath == "" && !fromStdin {
		return c.fail(1, "missing_input", "must specify either --file <path> or --stdin", "")
	}

	var source string
	if fromStdin {
		raw, err := io.ReadAll(io.LimitReader(c.stdin, skillMaxSourceBytes+1))
		if err != nil {
			return c.fail(1, "read_failed", err.Error(), "")
		}
		if len(raw) > skillMaxSourceBytes {
			return c.fail(1, "source_too_large", fmt.Sprintf("stdin source exceeds maximum size of %d bytes", skillMaxSourceBytes), "")
		}
		source = string(raw)
	} else {
		var err error
		source, err = readRegularFileBounded(resolvePath(filePath), skillMaxSourceBytes)
		if err != nil {
			return c.fail(1, "read_failed", err.Error(), "")
		}
	}

	// Validate in QuickJS BEFORE calling IPC or touching disk.
	sk, _, warnings, errs := validateSkillSourceOffline(skillsDir(c.paths.DataDir), stem, source)
	if len(errs) > 0 {
		return c.fail(1, "skill_validation_failed", strings.Join(errs, "; "), "Fix the skill JS module and run 'indirect-code skills validate'.")
	}

	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "POST", "/v1/skills", map[string]any{
			"stem":      stem,
			"source":    source,
			"overwrite": overwrite,
		}, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			c.printf("Created skill %q (%s.js) (online).\n", sk.Name, stem)
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	return c.withOfflineWriteLock(func() int {
		sDir := skillsDir(c.paths.DataDir)
		targetPath, exists, err := checkConfinedSkillFile(sDir, stem, true, true)
		if err != nil {
			return c.fail(1, "skill_path_error", err.Error(), "")
		}
		if exists && !overwrite {
			return c.fail(1, "skill_exists", fmt.Sprintf("skill file %q already exists (pass --overwrite to replace)", stem+".js"), "")
		}
		if err := durable.Write(targetPath, []byte(source)); err != nil {
			return c.fail(1, "write_failed", err.Error(), "")
		}
		if c.jsonMode {
			return c.writeJSON(map[string]any{
				"ok":       true,
				"mode":     "offline",
				"stem":     stem,
				"name":     sk.Name,
				"path":     targetPath,
				"warnings": warnings,
			})
		}
		c.printf("Created skill %q at %s\n", sk.Name, targetPath)
		return 0
	})
}

func (c *cliContext) runSkillsDelete(args []string) int {
	var (
		stem string
		yes  bool
	)
	for _, a := range args {
		switch a {
		case "--yes", "-y":
			yes = true
		case "-h", "--help":
			c.printSkillsHelp()
			return 0
		default:
			if strings.HasPrefix(a, "-") {
				return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
			}
			if stem == "" {
				stem = strings.TrimSpace(a)
			}
		}
	}
	if stem == "" {
		return c.fail(1, "missing_argument", "skill stem is required", "Usage: indirect-code skills delete <stem> --yes")
	}
	if isReservedBuiltinStem(stem) || isReservedBuiltinName(stem) {
		return c.fail(1, "builtin_protected", fmt.Sprintf("built-in skill %q cannot be deleted", stem), "")
	}
	if err := validateExistingSkillStem(stem); err != nil {
		return c.fail(1, "invalid_stem", err.Error(), "")
	}
	if !yes {
		return c.fail(2, "confirmation_required", "deleting a skill requires --yes", fmt.Sprintf("Run: indirect-code skills delete %s --yes", stem))
	}

	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "DELETE", "/v1/skills/"+url.PathEscape(stem), nil, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			c.printf("Deleted skill %q (online).\n", stem)
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	return c.withOfflineWriteLock(func() int {
		sDir := skillsDir(c.paths.DataDir)
		targetPath, exists, err := checkConfinedSkillFile(sDir, stem, false, true)
		if err != nil {
			return c.fail(1, "skill_path_error", err.Error(), "")
		}
		if !exists {
			return c.fail(1, "skill_not_found", fmt.Sprintf("skill file %q not found", stem+".js"), "")
		}
		if err := os.Remove(targetPath); err != nil {
			return c.fail(1, "delete_failed", err.Error(), "")
		}
		if c.jsonMode {
			return c.writeJSON(map[string]any{"ok": true, "mode": "offline", "stem": stem, "deleted": true})
		}
		c.printf("Deleted skill %s (offline).\n", targetPath)
		return 0
	})
}

func (c *cliContext) runSkillsReload(args []string) int {
	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "POST", "/v1/skills/reload", map[string]any{}, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			c.println("Reloaded skills in live daemon.")
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}
	loaded, errs := skills.LoadWithModules(skillsDir(c.paths.DataDir), builtinSkillSources())
	if c.jsonMode {
		errStrs := make([]string, 0, len(errs))
		for _, e := range errs {
			errStrs = append(errStrs, e.Error())
		}
		return c.writeJSON(map[string]any{
			"ok":     len(errs) == 0,
			"mode":   "offline",
			"loaded": len(loaded),
			"errors": errStrs,
		})
	}
	c.printf("Offline skill scan: %d standalone skill(s), %d error(s).\n", len(loaded), len(errs))
	if len(errs) > 0 {
		return 1
	}
	return 0
}

// ============================================================================
// PROJECTS SUBCOMMANDS
// ============================================================================

func loadProjectsOffline(dataDir string) []ProjectEntry {
	path := filepath.Join(dataDir, "projects.json")
	data, _ := os.ReadFile(path)
	var list []ProjectEntry
	_ = json.Unmarshal(data, &list)
	home, _ := os.UserHomeDir()
	cleanHome := filepath.Clean(home)
	found := false
	for i := range list {
		if home != "" && filepath.Clean(resolvePath(list[i].Path)) == cleanHome {
			list[i].Path, list[i].Name, list[i].Protected = home, "Home", true
			found = true
		}
	}
	if !found && home != "" {
		list = append(list, ProjectEntry{ID: "home", Name: "Home", Path: home, Protected: true})
	}
	return list
}

func (c *cliContext) runProjects(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		c.printProjectsHelp()
		return 0
	}
	sub := strings.ToLower(args[0])
	rest := args[1:]
	switch sub {
	case "list", "ls":
		return c.runProjectsList(rest)
	case "add":
		return c.runProjectsAdd(rest)
	case "remove", "rm", "delete":
		return c.runProjectsRemove(rest)
	default:
		return c.fail(1, "unknown_subcommand", fmt.Sprintf("unknown projects subcommand %q", sub), "Run 'indirect-code projects --help'")
	}
}

func (c *cliContext) printProjectsHelp() {
	c.println("Usage: indirect-code projects <subcommand> [options]")
	c.println("")
	c.println("Subcommands:")
	c.println("  list [--json]                      List registered projects")
	c.println("  add <path> [--name NAME] [--json]  Register an existing directory as a project")
	c.println("  remove <id> --yes [--json]         Remove a project and cascade-purge its sessions")
}

func (c *cliContext) runProjectsList(args []string) int {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			c.printProjectsHelp()
			return 0
		}
		return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
	}

	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "GET", "/v1/projects", nil, &resp)
		if err == nil && resp != nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			if list, ok := resp["projects"].([]any); ok {
				for _, item := range list {
					if m, ok := item.(map[string]any); ok {
						c.printf("%-22s %-20s %s\n", fmt.Sprint(m["id"]), fmt.Sprint(m["name"]), fmt.Sprint(m["path"]))
					}
				}
				return 0
			}
		} else if err != nil {
			fb, code := c.handleIPCErrorOrFallback(err, true)
			if !fb {
				return code
			}
		}
	}

	list := loadProjectsOffline(c.paths.DataDir)
	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":       true,
			"mode":     "offline",
			"projects": list,
		})
	}
	c.printf("%-22s %-20s %s\n", "ID", "NAME", "PATH")
	for _, pr := range list {
		c.printf("%-22s %-20s %s\n", pr.ID, pr.Name, pr.Path)
	}
	return 0
}

func (c *cliContext) runProjectsAdd(args []string) int {
	var (
		rawPath string
		name    string
	)
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--name" && i+1 < len(args):
			i++
			name = strings.TrimSpace(args[i])
		case strings.HasPrefix(a, "--name="):
			name = strings.TrimSpace(strings.TrimPrefix(a, "--name="))
		case a == "-h" || a == "--help":
			c.printProjectsHelp()
			return 0
		case strings.HasPrefix(a, "-"):
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
		default:
			if rawPath == "" {
				rawPath = strings.TrimSpace(a)
			}
		}
	}
	if rawPath == "" {
		return c.fail(1, "missing_argument", "project directory path is required", "Usage: indirect-code projects add <path> [--name NAME]")
	}
	resolved := resolvePath(rawPath)
	if abs, err := filepath.Abs(filepath.Clean(resolved)); err == nil {
		resolved = abs
	}
	st, err := os.Stat(resolved)
	if err != nil || !st.IsDir() {
		return c.fail(1, "invalid_path", fmt.Sprintf("project path %q does not exist or is not a directory", resolved), "")
	}

	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "POST", "/v1/projects", map[string]any{
			"path": resolved,
			"name": name,
		}, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			c.printf("Added project %s (online).\n", resolved)
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	return c.withOfflineWriteLock(func() int {
		list := loadProjectsOffline(c.paths.DataDir)
		cleanResolved := filepath.Clean(resolved)
		for _, pr := range list {
			if sameCleanPath(pr.Path, cleanResolved) {
				if c.jsonMode {
					return c.writeJSON(map[string]any{"ok": true, "mode": "offline", "project": pr, "existed": true})
				}
				c.printf("Project already registered: %s (%s)\n", pr.Name, pr.ID)
				return 0
			}
		}
		if name == "" {
			name = filepath.Base(cleanResolved)
			if name == "" || name == "." {
				name = cleanResolved
			}
		}
		if runes := []rune(name); len(runes) > 80 {
			name = string(runes[:80])
		}
		entry := ProjectEntry{
			ID:        fmt.Sprintf("proj_%d", time.Now().UnixNano()/1000),
			Name:      name,
			Path:      cleanResolved,
			CreatedAt: time.Now().UnixMilli(),
		}
		next := append([]ProjectEntry{entry}, list...)
		if err := os.MkdirAll(c.paths.DataDir, 0o700); err != nil {
			return c.fail(1, "write_failed", err.Error(), "")
		}
		data, _ := json.MarshalIndent(next, "", "  ")
		if err := writeAtomicFile(filepath.Join(c.paths.DataDir, "projects.json"), data); err != nil {
			return c.fail(1, "write_failed", err.Error(), "")
		}
		if c.jsonMode {
			return c.writeJSON(map[string]any{"ok": true, "mode": "offline", "project": entry})
		}
		c.printf("Added project %s (%s) -> %s\n", entry.Name, entry.ID, entry.Path)
		return 0
	})
}

func (c *cliContext) runProjectsRemove(args []string) int {
	var (
		id  string
		yes bool
	)
	for _, a := range args {
		switch a {
		case "--yes", "-y":
			yes = true
		case "-h", "--help":
			c.printProjectsHelp()
			return 0
		default:
			if strings.HasPrefix(a, "-") {
				return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
			}
			if id == "" {
				id = strings.TrimSpace(a)
			}
		}
	}
	if id == "" {
		return c.fail(1, "missing_argument", "project ID is required", "Usage: indirect-code projects remove <id> --yes")
	}
	if !yes {
		return c.fail(2, "confirmation_required", "removing a project cascades deletion of all its sessions; pass --yes to confirm", fmt.Sprintf("Run: indirect-code projects remove %s --yes", id))
	}

	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "DELETE", "/v1/projects/"+url.PathEscape(id), nil, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			c.printf("Removed project %s (online).\n", id)
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	return c.withOfflineWriteLock(func() int {
		list := loadProjectsOffline(c.paths.DataDir)
		var doomed *ProjectEntry
		next := make([]ProjectEntry, 0, len(list))
		for _, pr := range list {
			if pr.ID == id {
				cp := pr
				doomed = &cp
				continue
			}
			next = append(next, pr)
		}
		if doomed == nil {
			return c.fail(1, "project_not_found", fmt.Sprintf("project %q not found", id), "")
		}
		if doomed.Protected {
			return c.fail(1, "project_protected", "the default Home project cannot be removed", "")
		}

		// Cascade purge every session owned by the deleted project (AGENTS.md invariant).
		st := newDiskStore(c.paths.DataDir)
		purged := 0
		for _, sid := range st.listSessionIDs() {
			meta, err := st.readMeta(sid)
			if err != nil {
				continue
			}
			dir := meta.SourceCWD
			if dir == "" {
				dir = meta.CWD
			}
			owner := projectForDirectory(dir, list)
			if owner != nil && owner.ID == doomed.ID {
				if perr := st.v2.PurgeSession(c.paths.RootDir, sid); perr == nil {
					purged++
				}
			}
		}

		data, _ := json.MarshalIndent(next, "", "  ")
		if err := writeAtomicFile(filepath.Join(c.paths.DataDir, "projects.json"), data); err != nil {
			return c.fail(1, "write_failed", err.Error(), "")
		}
		if c.jsonMode {
			return c.writeJSON(map[string]any{
				"ok":             true,
				"mode":           "offline",
				"projectId":      id,
				"purgedSessions": purged,
			})
		}
		c.printf("Removed project %s (%s) and purged %d session(s).\n", doomed.Name, id, purged)
		return 0
	})
}
