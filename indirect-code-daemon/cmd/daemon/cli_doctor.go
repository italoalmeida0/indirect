package main

import (
	"bytes"
	"context"
	"encoding/json"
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

	"indirect/indirect-code-daemon/packages/plugins"
	"indirect/indirect-code-daemon/packages/processutil"
	"indirect/indirect-code-daemon/packages/runner"
	"indirect/indirect-code-daemon/packages/skills"
)

const (
	doctorMaxSessionScan = 500
	tailLogDefaultLines  = 100
	tailLogMaxLines      = 2000
	tailLogMaxReadBytes  = 4 * 1024 * 1024
)

var (
	cliURLPattern = regexp.MustCompile(`(?i)\b(?:https?|wss?|socks5h?|ftp)://[^\s"'<>]+`)
	cliKVSecretRe = regexp.MustCompile(`(?i)\b(daemon_token|api_key|apikey|access_token|refresh_token|client_secret|password|passwd|secret|token|authorization)\s*([=:])\s*("[^"]*"|'[^']*'|[^\s,;]+)`)
	cliBearerRe   = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]{6,}`)
	cliTokenLitRe = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{16,}|xox[baprs]-[A-Za-z0-9-]{12,}|AKIA[0-9A-Z]{16})\b`)
)

func effectiveCLIVersion() string {
	if daemonVersion != "" && daemonVersion != "dev" {
		return daemonVersion
	}
	if Version != "" {
		return Version
	}
	if launcherVersion != "" {
		return launcherVersion
	}
	return "dev"
}

func isSensitiveConfigKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if k == "" {
		return false
	}
	for _, pat := range []string{
		"token", "secret", "password", "passwd",
		"apikey", "api_key", "authorization", "cookie",
		"private_key", "privatekey", "access_key", "accesskey",
		"credential",
	} {
		if strings.Contains(k, pat) {
			return true
		}
	}
	return false
}

func isSensitiveQueryParam(param string) bool {
	k := strings.ToLower(strings.TrimSpace(param))
	if isSensitiveConfigKey(k) {
		return true
	}
	switch k {
	case "key", "auth", "sig", "signature", "session", "session_id", "code", "pwd", "pass":
		return true
	}
	return false
}

// redactSingleURL strips userinfo credentials (https://user:pass@host ->
// https://***@host) and redacts secret query parameters in a single URL.
func redactSingleURL(raw string) string {
	// Trim trailing sentence punctuation while preserving it after redaction.
	trimmed := raw
	suffix := ""
	for len(trimmed) > 0 {
		last := trimmed[len(trimmed)-1]
		if last == '.' || last == ',' || last == ')' || last == ']' || last == ';' {
			suffix = string(last) + suffix
			trimmed = trimmed[:len(trimmed)-1]
		} else {
			break
		}
	}

	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw
	}
	changed := false
	hasUser := u.User != nil
	if hasUser {
		u.User = nil
		changed = true
	}
	if u.RawQuery != "" {
		parts := strings.Split(u.RawQuery, "&")
		for i, part := range parts {
			if part == "" {
				continue
			}
			k, _, hasEq := strings.Cut(part, "=")
			decodedKey, _ := url.QueryUnescape(k)
			if isSensitiveQueryParam(k) || isSensitiveQueryParam(decodedKey) {
				if hasEq {
					parts[i] = k + "=REDACTED"
				} else {
					parts[i] = k
				}
				changed = true
			}
		}
		if changed {
			u.RawQuery = strings.Join(parts, "&")
		}
	}
	if !changed {
		return raw
	}
	out := u.String()
	if hasUser {
		prefix := u.Scheme + "://"
		if strings.HasPrefix(out, prefix) {
			out = prefix + "***@" + out[len(prefix):]
		}
	}
	return out + suffix
}

// redactURLSecrets scrubs credentials from any URLs embedded inside s.
func redactURLSecrets(s string) string {
	if s == "" || !strings.Contains(s, "://") {
		return s
	}
	return cliURLPattern.ReplaceAllStringFunc(s, redactSingleURL)
}

// redactSecretLine applies layered credential redaction to diagnostic text or log lines.
func redactSecretLine(line string) string {
	if line == "" {
		return line
	}
	out := line
	if r := globalSecretRedactor.Load(); r != nil {
		out = r.Redact(out)
	}
	out = redactURLSecrets(out)
	out = cliBearerRe.ReplaceAllString(out, "$1 [REDACTED]")
	out = cliTokenLitRe.ReplaceAllString(out, "[REDACTED]")
	out = cliKVSecretRe.ReplaceAllString(out, "$1$2[REDACTED]")
	return out
}

func redactAdminValue(parentKey, key string, val any) any {
	inHeaders := strings.EqualFold(parentKey, "headers")
	sensitive := inHeaders || isSensitiveConfigKey(key)

	switch v := val.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, elem := range v {
			if sensitive {
				out[k] = redactAdminValue(key, k, "[REDACTED]")
				continue
			}
			out[k] = redactAdminValue(key, k, elem)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, elem := range v {
			out[i] = redactAdminValue(parentKey, key, elem)
		}
		return out
	case string:
		if sensitive {
			if strings.TrimSpace(v) == "" {
				return ""
			}
			return "[REDACTED]"
		}
		return redactSecretLine(v)
	default:
		if sensitive && v != nil {
			return "[REDACTED]"
		}
		return v
	}
}

// redactConfigForAdmin returns a deep-redacted map view of cfg suitable for
// Admin IPC and CLI output. Never leaks daemonToken, apiKey, header values,
// URL passwords, or secret query parameters.
func redactConfigForAdmin(cfg *DaemonConfig) map[string]any {
	if cfg == nil {
		return map[string]any{}
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return map[string]any{}
	}
	redacted, _ := redactAdminValue("", "", m).(map[string]any)
	if redacted == nil {
		return map[string]any{}
	}
	return redacted
}

// tailRedactedLog reads the tail of <rootDir>/logs/{daemon,install,boot}.log,
// applies secret redaction BEFORE optional regex filtering, and caps lines.
func tailRedactedLog(rootDir, source string, lines int, grepPat string) ([]string, string, error) {
	src := strings.ToLower(strings.TrimSpace(source))
	if src == "" {
		src = "daemon"
	}
	var filename string
	switch src {
	case "daemon":
		filename = "daemon.log"
	case "install":
		filename = "install.log"
	case "boot":
		filename = "boot.log"
	default:
		return nil, "", fmt.Errorf("unsupported log source %q (expected daemon, install, or boot)", source)
	}

	if lines <= 0 {
		lines = tailLogDefaultLines
	}
	if lines > tailLogMaxLines {
		lines = tailLogMaxLines
	}

	var re *regexp.Regexp
	if strings.TrimSpace(grepPat) != "" {
		var err error
		re, err = regexp.Compile(grepPat)
		if err != nil {
			return nil, "", fmt.Errorf("invalid --grep pattern: %w", err)
		}
	}

	logPath := filepath.Join(rootDir, "logs", filename)
	f, err := os.Open(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, logPath, nil
		}
		return nil, logPath, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return nil, logPath, err
	}
	size := st.Size()
	startOff := int64(0)
	truncatedHead := false
	if size > tailLogMaxReadBytes {
		startOff = size - tailLogMaxReadBytes
		truncatedHead = true
	}
	if startOff > 0 {
		if _, err := f.Seek(startOff, io.SeekStart); err != nil {
			return nil, logPath, err
		}
	}
	raw, err := io.ReadAll(io.LimitReader(f, tailLogMaxReadBytes))
	if err != nil {
		return nil, logPath, err
	}
	if truncatedHead {
		if nl := bytes.IndexByte(raw, '\n'); nl >= 0 {
			raw = raw[nl+1:]
		}
	}

	// Best-effort load known installation secrets so raw daemon tokens never appear in logs.
	extraRedactor := buildOfflineRedactor(rootDir)

	split := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	if len(split) > 0 && split[len(split)-1] == "" {
		split = split[:len(split)-1]
	}

	filtered := make([]string, 0, min(len(split), lines))
	for _, line := range split {
		clean := redactSecretLine(line)
		if extraRedactor != nil {
			clean = extraRedactor.Redact(clean)
		}
		if re != nil && !re.MatchString(clean) {
			continue
		}
		filtered = append(filtered, clean)
	}
	if len(filtered) > lines {
		filtered = filtered[len(filtered)-lines:]
	}
	return filtered, logPath, nil
}

func buildOfflineRedactor(rootDir string) *plugins.SecretRedactor {
	paths := resolvePathsFromBase(rootDir)
	var vals []string
	if cfg, err := loadDaemonConfig(paths.DataDir); err == nil && cfg != nil {
		if cfg.DaemonToken != "" {
			vals = append(vals, cfg.DaemonToken)
		}
		if cfg.APIKey != "" {
			vals = append(vals, cfg.APIKey)
		}
	}
	if sec, err := plugins.NewSecretStore(filepath.Join(paths.DataDir, "mcp_secrets.json")); err == nil && sec != nil {
		vals = append(vals, sec.AllValues()...)
	}
	if len(vals) == 0 {
		return nil
	}
	return plugins.NewSecretRedactor(vals...)
}

func validateProxyURL(raw string) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return fmt.Errorf("invalid proxy URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("unsupported proxy scheme %q (expected http, https, socks5, or socks5h)", u.Scheme)
	}
	if strings.TrimSpace(u.Host) == "" {
		return fmt.Errorf("proxy URL is missing host")
	}
	return nil
}

// isDangerousMCPEnvKey blocks dynamic-linker / shell / runtime injection env
// variables from being configured on MCP stdio servers.
func isDangerousMCPEnvKey(key string) bool {
	u := strings.ToUpper(strings.TrimSpace(key))
	if u == "" {
		return false
	}
	if strings.HasPrefix(u, "LD_") || strings.HasPrefix(u, "DYLD_") ||
		strings.HasPrefix(u, "INDIRECT_") || strings.HasPrefix(u, "__INDIRECT_") {
		return true
	}
	switch u {
	case "NODE_OPTIONS", "NODE_EXTRA_CA_CERTS",
		"BASH_ENV", "ENV", "PROMPT_COMMAND", "SHELLOPTS", "BASHOPTS", "PS4", "IFS",
		"PYTHONSTARTUP", "PYTHONINSPECT",
		"RUBYOPT", "PERL5OPT", "PERL5LIB",
		"GCONV_PATH", "ZDOTDIR", "HOSTALIASES", "LOCALDOMAIN", "RES_OPTIONS",
		"COMSPEC", "PATHEXT", "GATEWAY_SECRET", "META_API_KEY", "ADMIN_PASSWORD":
		return true
	}
	return false
}

func findDangerousMCPEnvKeys(env map[string]string) []string {
	var bad []string
	for k := range env {
		if isDangerousMCPEnvKey(k) {
			bad = append(bad, k)
		}
	}
	sort.Strings(bad)
	return bad
}

func doctorStatusRank(status string) int {
	switch status {
	case "fail":
		return 0
	case "warning":
		return 1
	default:
		return 2
	}
}

func mergeCheckStatus(cur, next string) string {
	if doctorStatusRank(next) < doctorStatusRank(cur) {
		return next
	}
	return cur
}

func isRunnerStateAlive(rSt *runner.State) bool {
	if rSt == nil || rSt.PID <= 0 {
		return false
	}
	return processutil.Matches(rSt.PID, rSt.ProcessIdentity) || (rSt.ProcessIdentity == "" && processutil.Alive(rSt.PID))
}

// runDoctorOnDisk executes comprehensive 6-subsystem diagnostics (daemon, config,
// skills, plugins, mcps, sessions), sorts checks fail -> warning -> ok, and
// optionally applies safe recommended repairs after creating a timestamped backup.
func runDoctorOnDisk(rootDir, dataDir, slot string, online bool, liveSkillErrs map[string]string, activeSessionIDs map[string]bool, fix, dryRun bool) doctorReport {
	return runDoctorOnDiskWithSessionLock(rootDir, dataDir, slot, online, liveSkillErrs, activeSessionIDs, fix, dryRun, nil)
}

func runDoctorOnDiskWithSessionLock(rootDir, dataDir, slot string, online bool, liveSkillErrs map[string]string, activeSessionIDs map[string]bool, fix, dryRun bool, sessionLock func(id string) (func(), bool)) doctorReport {
	mode := "offline"
	if online {
		mode = "online"
	}
	report := doctorReport{
		SchemaVersion: 1,
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		Mode:          mode,
		OverallStatus: "ok",
		Version:       effectiveCLIVersion(),
		RootDir:       rootDir,
		DataDir:       dataDir,
		Slot:          slot,
	}

	var backupDir string
	ensureBackupDir := func() (string, error) {
		if backupDir != "" {
			return backupDir, nil
		}
		root := filepath.Join(dataDir, "backups")
		if err := os.MkdirAll(root, 0o700); err != nil {
			return "", err
		}
		ts := time.Now().UTC().Format("20060102-150405")
		base := "doctor-" + ts
		cand := filepath.Join(root, base)
		for n := 1; ; n++ {
			if _, err := os.Stat(cand); os.IsNotExist(err) {
				break
			}
			cand = filepath.Join(root, fmt.Sprintf("%s-%d", base, n))
		}
		if err := os.MkdirAll(cand, 0o700); err != nil {
			return "", err
		}
		backupDir = cand
		return backupDir, nil
	}
	backupFile := func(src, relDst string) error {
		bdir, err := ensureBackupDir()
		if err != nil {
			return err
		}
		return copySingleFile(src, filepath.Join(bdir, relDst), 0o600)
	}

	canMutate := fix && !dryRun
	hasRecommendedFixes := false

	// ---- 1. daemon check ----
	{
		t0 := time.Now()
		chk := doctorCheck{
			ID:       "daemon",
			Category: "runtime",
			Status:   "ok",
		}
		slotsDir := filepath.Join(rootDir, "slots")
		if st, err := os.Stat(slotsDir); err == nil && st.IsDir() {
			if active := readActiveSlot(slotsDir); active == "" {
				chk.Status = mergeCheckStatus(chk.Status, "warning")
				chk.Issues = append(chk.Issues, doctorIssue{
					Severity: "warning",
					Code:     "invalid_active_slot",
					Cause:    "slots/active is missing or does not name slot 'a' or 'b'",
					Remedy:   "Start the daemon boot supervisor ('indirect-code --check-only') to repair slot layout.",
				})
			}
		}

		pidPath := filepath.Join(dataDir, "daemon.pid")
		livePID := ""
		if raw, err := os.ReadFile(pidPath); err == nil {
			pid := strings.TrimSpace(string(raw))
			if pid != "" && pidAlive(pid) {
				livePID = pid
			} else if !online {
				hasRecommendedFixes = true
				chk.Status = mergeCheckStatus(chk.Status, "warning")
				chk.Issues = append(chk.Issues, doctorIssue{
					Severity:    "warning",
					Code:        "stale_pidfile",
					Cause:       fmt.Sprintf("stale daemon.pid points to dead pid %q", pid),
					Remedy:      "Remove stale daemon.pid (automatic with --fix).",
					Recommended: true,
					Fields:      map[string]string{"path": pidPath, "pid": pid},
				})
				if canMutate {
					if berr := backupFile(pidPath, "daemon.pid"); berr == nil {
						if rerr := os.Remove(pidPath); rerr == nil {
							report.AppliedFixes = append(report.AppliedFixes, "removed stale daemon.pid (pid "+pid+")")
						}
					}
				}
			}
		}

		ipcPath := filepath.Join(rootDir, adminIPCFileName)
		if desc, _, err := readAdminIPCDescriptor(rootDir); err == nil && desc != nil {
			if !isAdminIPCDescriptorAlive(desc) && !online {
				hasRecommendedFixes = true
				chk.Status = mergeCheckStatus(chk.Status, "warning")
				chk.Issues = append(chk.Issues, doctorIssue{
					Severity:    "warning",
					Code:        "stale_admin_ipc",
					Cause:       fmt.Sprintf("stale %s references dead pid %d", adminIPCFileName, desc.PID),
					Remedy:      "Remove stale admin-ipc.json (automatic with --fix).",
					Recommended: true,
					Fields:      map[string]string{"pid": strconv.Itoa(desc.PID)},
				})
				if canMutate {
					// Security invariant: NEVER copy admin-ipc.json (which holds a bearer token) into backups/.
					if rerr := os.Remove(ipcPath); rerr == nil {
						report.AppliedFixes = append(report.AppliedFixes, fmt.Sprintf("removed stale %s (dead pid %d)", adminIPCFileName, desc.PID))
					}
				}
			}
		} else if err != nil && !os.IsNotExist(err) && !online {
			hasRecommendedFixes = true
			chk.Status = mergeCheckStatus(chk.Status, "warning")
			chk.Issues = append(chk.Issues, doctorIssue{
				Severity:    "warning",
				Code:        "corrupt_admin_ipc",
				Cause:       fmt.Sprintf("corrupt %s: %v", adminIPCFileName, err),
				Remedy:      "Remove corrupt admin-ipc.json (automatic with --fix).",
				Recommended: true,
			})
			if canMutate {
				// Security invariant: NEVER copy admin-ipc.json into backups/.
				if rerr := os.Remove(ipcPath); rerr == nil {
					report.AppliedFixes = append(report.AppliedFixes, "removed corrupt "+adminIPCFileName)
				}
			}
		}

		lockPath := filepath.Join(rootDir, adminIPCOfflineLockName)
		if staleLock, holderPID, reason := isOfflineLockStale(lockPath); staleLock {
			hasRecommendedFixes = true
			chk.Status = mergeCheckStatus(chk.Status, "warning")
			fields := map[string]string{"path": lockPath}
			if holderPID > 0 {
				fields["pid"] = strconv.Itoa(holderPID)
			}
			chk.Issues = append(chk.Issues, doctorIssue{
				Severity:    "warning",
				Code:        "stale_offline_lock",
				Cause:       reason,
				Remedy:      "Reap stale cli-offline.lock (automatic with --fix).",
				Recommended: true,
				Fields:      fields,
			})
			if canMutate {
				if rerr := reapStaleOfflineLock(lockPath); rerr == nil {
					report.AppliedFixes = append(report.AppliedFixes, "removed stale "+adminIPCOfflineLockName)
				}
			}
		}

		switch {
		case online:
			chk.Summary = fmt.Sprintf("daemon online (slot=%s)", slotLabel(slot))
		case livePID != "":
			chk.Summary = fmt.Sprintf("daemon pid %s alive (IPC unavailable)", livePID)
		case len(chk.Issues) > 0:
			chk.Summary = fmt.Sprintf("daemon offline with %d runtime warning(s)", len(chk.Issues))
		default:
			chk.Summary = fmt.Sprintf("daemon offline cleanly (slot=%s)", slotLabel(slot))
		}
		chk.DurationMs = time.Since(t0).Milliseconds()
		report.Checks = append(report.Checks, chk)
	}

	// ---- 2. config check ----
	var loadedCfg *DaemonConfig
	{
		t0 := time.Now()
		chk := doctorCheck{
			ID:       "config",
			Category: "configuration",
			Status:   "ok",
		}
		cfgPath := configFile(dataDir)
		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			if os.IsNotExist(err) {
				chk.Status = "warning"
				chk.Summary = "config.json not found (host not paired yet)"
				chk.Issues = append(chk.Issues, doctorIssue{
					Severity: "warning",
					Code:     "config_missing",
					Cause:    "config.json does not exist in active data directory",
					Remedy:   "Pair this host with 'indirect-code --connect <pairing-url>'.",
				})
			} else {
				chk.Status = "fail"
				chk.Summary = "failed to read config.json"
				chk.Issues = append(chk.Issues, doctorIssue{
					Severity: "error",
					Code:     "config_unreadable",
					Cause:    err.Error(),
				})
			}
		} else {
			var cfg DaemonConfig
			if jerr := json.Unmarshal(raw, &cfg); jerr != nil {
				chk.Status = "fail"
				chk.Summary = "config.json contains invalid JSON"
				chk.Issues = append(chk.Issues, doctorIssue{
					Severity: "error",
					Code:     "config_corrupt",
					Cause:    jerr.Error(),
					Remedy:   "Restore config.json from backups/ or re-pair the host.",
				})
			} else {
				loadedCfg = &cfg
				if verr := validateEditableConfig(&cfg); verr != nil {
					chk.Status = mergeCheckStatus(chk.Status, "fail")
					chk.Issues = append(chk.Issues, doctorIssue{
						Severity: "error",
						Code:     "config_invalid_settings",
						Cause:    verr.Error(),
						Remedy:   "Fix invalid setting via 'indirect-code config set <key> <value>'.",
					})
				}
				if perr := validateProxyURL(cfg.Settings.HTTPProxy); perr != nil {
					chk.Status = mergeCheckStatus(chk.Status, "fail")
					chk.Issues = append(chk.Issues, doctorIssue{
						Severity: "error",
						Code:     "config_invalid_proxy",
						Cause:    perr.Error(),
						Measured: redactURLSecrets(cfg.Settings.HTTPProxy),
						Remedy:   "Set a valid proxy URL or run 'indirect-code config unset settings.http_proxy'.",
					})
				}
				if strings.TrimSpace(cfg.GatewayURL) != "" {
					if _, gerr := gatewayHTTPBaseURL(cfg.GatewayURL); gerr != nil {
						chk.Status = mergeCheckStatus(chk.Status, "fail")
						chk.Issues = append(chk.Issues, doctorIssue{
							Severity: "error",
							Code:     "config_invalid_gateway_url",
							Cause:    gerr.Error(),
							Measured: redactURLSecrets(cfg.GatewayURL),
						})
					}
				}
				if len(chk.Issues) == 0 {
					chk.Summary = fmt.Sprintf("config.json valid (host=%q, access=%s)", cfg.Name, effectiveAccessLabel(cfg.Settings))
				} else {
					chk.Summary = fmt.Sprintf("config.json has %d validation issue(s)", len(chk.Issues))
				}
			}
		}
		chk.DurationMs = time.Since(t0).Milliseconds()
		report.Checks = append(report.Checks, chk)
	}

	// ---- 3. skills check ----
	{
		t0 := time.Now()
		chk := doctorCheck{
			ID:       "skills",
			Category: "customization",
			Status:   "ok",
		}
		builtins, builtinErrs := builtinSkills()
		sDir := skillsDir(dataDir)
		loadedDisk, loadErrs := skills.LoadWithModules(sDir, builtinSkillSources())
		seenErr := map[string]bool{}
		addSkillErr := func(file, msg string) {
			clean := sanitizeSkillErrorPath(msg, sDir)
			key := strings.ToLower(file + "|" + clean)
			if seenErr[key] {
				return
			}
			seenErr[key] = true
			chk.Status = mergeCheckStatus(chk.Status, "fail")
			fields := map[string]string{}
			if file != "" {
				fields["file"] = file
			}
			chk.Issues = append(chk.Issues, doctorIssue{
				Severity: "error",
				Code:     "skill_load_error",
				Cause:    clean,
				Remedy:   "Fix the JavaScript module and verify with 'indirect-code skills validate <file>'.",
				Fields:   fields,
			})
		}

		for _, e := range builtinErrs {
			addSkillErr("builtin", e.Error())
		}
		for _, e := range loadErrs {
			stem, file, ok := parseSkillFileError(sanitizeSkillErrorPath(e.Error(), sDir))
			if ok {
				addSkillErr(file, e.Error())
				_ = stem
			} else {
				addSkillErr("", e.Error())
			}
		}
		for name, sk := range loadedDisk {
			if _, isBuiltin := builtins[name]; isBuiltin {
				file := "skills/" + filepath.Base(sk.Path)
				addSkillErr(file, fmt.Sprintf("skill %s: name %q is reserved by a builtin skill; the user skill is ignored", filepath.Base(sk.Path), name))
			}
		}
		if len(liveSkillErrs) > 0 {
			keys := make([]string, 0, len(liveSkillErrs))
			for k := range liveSkillErrs {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				addSkillErr(k, liveSkillErrs[k])
			}
		}

		if len(chk.Issues) == 0 {
			chk.Summary = fmt.Sprintf("%d builtin + %d standalone skill(s) loaded cleanly", len(builtins), len(loadedDisk))
		} else {
			chk.Summary = fmt.Sprintf("%d skill load error(s) detected", len(chk.Issues))
			chk.Remediation = "Run 'indirect-code skills list --errors-only' and 'indirect-code skills validate <file>'."
		}
		chk.DurationMs = time.Since(t0).Milliseconds()
		report.Checks = append(report.Checks, chk)
	}

	// ---- 4. plugins check ----
	var discoveredPlugins []*plugins.Plugin
	{
		t0 := time.Now()
		chk := doctorCheck{
			ID:       "plugins",
			Category: "customization",
			Status:   "ok",
		}
		pluginsRoot := filepath.Join(rootDir, "plugins")
		globalPlugins, dirFindings := plugins.LoadDir(pluginsRoot, plugins.ScopeGlobal)
		discoveredPlugins = append(discoveredPlugins, globalPlugins...)

		for _, f := range dirFindings {
			sev := string(f.Severity)
			st := "warning"
			if f.Severity == plugins.SeverityError {
				st = "fail"
			}
			chk.Status = mergeCheckStatus(chk.Status, st)
			chk.Issues = append(chk.Issues, doctorIssue{
				Severity: sev,
				Code:     "plugin_" + f.Code,
				Cause:    f.Message,
				Fields:   map[string]string{"file": f.File},
			})
		}

		for _, pl := range globalPlugins {
			for _, f := range pl.Findings {
				if f.Severity == plugins.SeverityNote {
					continue
				}
				st := "warning"
				if f.Severity == plugins.SeverityError {
					st = "fail"
				}
				chk.Status = mergeCheckStatus(chk.Status, st)
				chk.Issues = append(chk.Issues, doctorIssue{
					Severity: string(f.Severity),
					Code:     "plugin_" + f.Code,
					Cause:    fmt.Sprintf("plugin %q (%s): %s", pl.Dir, f.File, f.Message),
					Remedy:   fmt.Sprintf("Run 'indirect-code plugins validate %s --strict'.", pl.RootDir),
					Fields:   map[string]string{"plugin": pl.Dir, "file": f.File},
				})
			}
			if len(pl.SkillFiles) > 0 {
				_, skErrs := skills.LoadPluginSkills(pl.Dir, pl.EffectiveName(), pl.EffectiveDisplayName(), pl.Scope, filepath.Join(pl.RootDir, "skills"), builtinSkillSources())
				for _, se := range skErrs {
					chk.Status = mergeCheckStatus(chk.Status, "fail")
					chk.Issues = append(chk.Issues, doctorIssue{
						Severity: "error",
						Code:     "plugin_skill_error",
						Cause:    fmt.Sprintf("plugin %q: %v", pl.Dir, se),
						Remedy:   fmt.Sprintf("Fix the plugin skill and run 'indirect-code plugins validate %s'.", pl.RootDir),
						Fields:   map[string]string{"plugin": pl.Dir},
					})
				}
			}
		}

		// Detect stale .staging-* / .backup-* directories inside <root>/plugins.
		if entries, err := os.ReadDir(pluginsRoot); err == nil {
			cutoff := time.Now().Add(-1 * time.Hour)
			for _, e := range entries {
				name := e.Name()
				if !strings.HasPrefix(name, ".staging-") && !strings.HasPrefix(name, ".backup-") {
					continue
				}
				info, ierr := e.Info()
				if ierr != nil || info.ModTime().After(cutoff) {
					continue
				}
				hasRecommendedFixes = true
				chk.Status = mergeCheckStatus(chk.Status, "warning")
				chk.Issues = append(chk.Issues, doctorIssue{
					Severity:    "warning",
					Code:        "plugin_staging_orphan",
					Cause:       fmt.Sprintf("leftover plugin staging directory %q", name),
					Remedy:      "Clean stale staging directory (automatic with --fix).",
					Recommended: true,
					Fields:      map[string]string{"dir": name},
				})
				if canMutate {
					if rerr := plugins.RemoveDirWithRetry(filepath.Join(pluginsRoot, name)); rerr == nil {
						report.AppliedFixes = append(report.AppliedFixes, "removed stale plugin staging dir "+name)
					}
				}
			}
		}

		if len(chk.Issues) == 0 {
			chk.Summary = fmt.Sprintf("%d installed global plugin(s) validated cleanly", len(globalPlugins))
		} else {
			chk.Summary = fmt.Sprintf("%d plugin issue(s) across %d installed plugin(s)", len(chk.Issues), len(globalPlugins))
		}
		chk.DurationMs = time.Since(t0).Milliseconds()
		report.Checks = append(report.Checks, chk)
	}

	// ---- 5. mcps check ----
	{
		t0 := time.Now()
		chk := doctorCheck{
			ID:       "mcps",
			Category: "integrations",
			Status:   "ok",
		}
		totalServers := 0
		checkMCPServerMap := func(sourceLabel string, servers map[string]plugins.MCPServerConfig) {
			names := make([]string, 0, len(servers))
			for k := range servers {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, name := range names {
				totalServers++
				srv := servers[name]
				tr := srv.Transport()
				if tr == "" {
					chk.Status = mergeCheckStatus(chk.Status, "fail")
					chk.Issues = append(chk.Issues, doctorIssue{
						Severity: "error",
						Code:     "mcp_invalid_transport",
						Cause:    fmt.Sprintf("%s server %q must declare either command or serverUrl (not both/neither)", sourceLabel, name),
						Fields:   map[string]string{"server": name, "source": sourceLabel},
					})
					continue
				}
				if tr == "streamable-http" {
					u, uerr := url.Parse(srv.EffectiveURL())
					if uerr != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
						chk.Status = mergeCheckStatus(chk.Status, "fail")
						chk.Issues = append(chk.Issues, doctorIssue{
							Severity: "error",
							Code:     "mcp_invalid_url",
							Cause:    fmt.Sprintf("%s server %q has invalid URL %q", sourceLabel, name, redactURLSecrets(srv.EffectiveURL())),
							Fields:   map[string]string{"server": name},
						})
					} else if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
						chk.Status = mergeCheckStatus(chk.Status, "warning")
						chk.Issues = append(chk.Issues, doctorIssue{
							Severity: "warning",
							Code:     "mcp_insecure_http",
							Cause:    fmt.Sprintf("%s server %q uses plain http:// for non-loopback host %q", sourceLabel, name, u.Hostname()),
							Fields:   map[string]string{"server": name},
						})
					}
				}
				if badEnv := findDangerousMCPEnvKeys(srv.Env); len(badEnv) > 0 {
					chk.Status = mergeCheckStatus(chk.Status, "fail")
					chk.Issues = append(chk.Issues, doctorIssue{
						Severity: "error",
						Code:     "mcp_dangerous_env",
						Cause:    fmt.Sprintf("%s server %q sets disallowed env injection var(s): %s", sourceLabel, name, strings.Join(badEnv, ", ")),
						Remedy:   "Remove dangerous dynamic-linker/shell env variables from the MCP server config.",
						Fields:   map[string]string{"server": name, "env": strings.Join(badEnv, ",")},
					})
				}
			}
		}

		// Global standalone mcp_config.json
		globalMCPPath := filepath.Join(rootDir, "mcp_config.json")
		if raw, err := os.ReadFile(globalMCPPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
			parsed, findings := plugins.ParseMCPConfig(raw, "mcp_config.json", false)
			for _, f := range findings {
				st := "warning"
				if f.Severity == plugins.SeverityError {
					st = "fail"
				}
				chk.Status = mergeCheckStatus(chk.Status, st)
				chk.Issues = append(chk.Issues, doctorIssue{
					Severity: string(f.Severity),
					Code:     "mcp_" + f.Code,
					Cause:    f.Message,
					Fields:   map[string]string{"file": "mcp_config.json"},
				})
			}
			if parsed != nil {
				checkMCPServerMap("global", parsed.MCPServers)
			}
		}

		// Plugin-bundled MCP servers
		for _, pl := range discoveredPlugins {
			if pl.MCPConfig != nil && len(pl.MCPConfig.MCPServers) > 0 {
				checkMCPServerMap("plugin:"+pl.Dir, pl.MCPConfig.MCPServers)
			}
		}

		// Stale MCP stdio PID files (<root>/mcp_pids/*.pid.json)
		pidDir := filepath.Join(rootDir, "mcp_pids")
		if entries, err := os.ReadDir(pidDir); err == nil && !online {
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".pid.json") {
					continue
				}
				p := filepath.Join(pidDir, e.Name())
				raw, rerr := os.ReadFile(p)
				if rerr != nil {
					continue
				}
				var rec struct {
					ServerID string `json:"serverId"`
					PID      int    `json:"pid"`
					Identity string `json:"identity"`
				}
				uerr := json.Unmarshal(raw, &rec)
				alive := uerr == nil && rec.PID > 0 && (processutil.Matches(rec.PID, rec.Identity) || (rec.Identity == "" && processutil.Alive(rec.PID)))
				dead := !alive
				if dead {
					hasRecommendedFixes = true
					chk.Status = mergeCheckStatus(chk.Status, "warning")
					chk.Issues = append(chk.Issues, doctorIssue{
						Severity:    "warning",
						Code:        "stale_mcp_pid",
						Cause:       fmt.Sprintf("stale MCP PID file %s (server=%q, pid=%d)", e.Name(), rec.ServerID, rec.PID),
						Remedy:      "Remove stale MCP PID tracking file (automatic with --fix).",
						Recommended: true,
						Fields:      map[string]string{"file": e.Name()},
					})
					if canMutate {
						if berr := backupFile(p, filepath.Join("mcp_pids", e.Name())); berr == nil {
							if remErr := os.Remove(p); remErr == nil {
								report.AppliedFixes = append(report.AppliedFixes, "removed stale mcp_pids/"+e.Name())
							}
						}
					}
				}
			}
		}

		if len(chk.Issues) == 0 {
			chk.Summary = fmt.Sprintf("%d configured MCP server(s) valid", totalServers)
		} else {
			chk.Summary = fmt.Sprintf("%d MCP issue(s) across %d configured server(s)", len(chk.Issues), totalServers)
		}
		chk.DurationMs = time.Since(t0).Milliseconds()
		report.Checks = append(report.Checks, chk)
	}

	// ---- 6. sessions + runners check ----
	{
		t0 := time.Now()
		chk := doctorCheck{
			ID:       "sessions",
			Category: "storage",
			Status:   "ok",
		}
		sessionIDs, truncated := collectAllSessionIDsBounded(dataDir, doctorMaxSessionScan)
		knownSessions := make(map[string]bool, len(sessionIDs))
		for _, sid := range sessionIDs {
			knownSessions[sid] = true
		}

		for _, sid := range sessionIDs {
			active := activeSessionIDs[sid]
			rep := inspectSessionOnDisk(rootDir, dataDir, sid, active)

			if !rep.MetaValid {
				chk.Status = mergeCheckStatus(chk.Status, "fail")
				chk.Issues = append(chk.Issues, doctorIssue{
					Severity: "error",
					Code:     "session_corrupt_meta",
					Cause:    fmt.Sprintf("session %s has invalid metadata: %s", sid, rep.MetaError),
					Remedy:   fmt.Sprintf("Inspect manually with 'indirect-code sessions inspect %s' and back up before taking action.", sid),
					Fields:   map[string]string{"sessionId": sid},
				})
				continue
			}

			repairReq := sessionRepairRequest{}
			hasSafeRepair := false

			if rep.WALTornTail || rep.WALCorruptLines > 0 {
				if rep.WALTornTail && rep.WALCorruptLines == 1 {
					chk.Status = mergeCheckStatus(chk.Status, "warning")
					rec := !active
					if rec {
						hasRecommendedFixes = true
						hasSafeRepair = true
						repairReq.DropCorruptTail = true
					}
					chk.Issues = append(chk.Issues, doctorIssue{
						Severity:    "warning",
						Code:        "session_wal_torn_tail",
						Cause:       fmt.Sprintf("session %s WAL has a torn trailing line", sid),
						Remedy:      fmt.Sprintf("Strip torn WAL tail via 'indirect-code sessions repair %s' (automatic with --fix).", sid),
						Recommended: rec,
						Fields:      map[string]string{"sessionId": sid},
					})
				} else {
					chk.Status = mergeCheckStatus(chk.Status, "fail")
					chk.Issues = append(chk.Issues, doctorIssue{
						Severity:    "error",
						Code:        "session_wal_corrupt",
						Cause:       fmt.Sprintf("session %s WAL has %d corrupt line(s) including interior corruption (not auto-fixable)", sid, rep.WALCorruptLines),
						Remedy:      fmt.Sprintf("Back up with 'indirect-code sessions backup %s' and inspect %s.wal.jsonl manually.", sid, sid),
						Recommended: false,
						Fields:      map[string]string{"sessionId": sid},
					})
				}
			}

			if len(rep.DanglingToolCalls) > 0 {
				chk.Status = mergeCheckStatus(chk.Status, "warning")
				rec := !active
				if rec {
					hasRecommendedFixes = true
					hasSafeRepair = true
					repairReq.CloseDanglingTools = true
				}
				chk.Issues = append(chk.Issues, doctorIssue{
					Severity:    "warning",
					Code:        "session_dangling_tools",
					Cause:       fmt.Sprintf("session %s has %d dangling tool call(s): %s", sid, len(rep.DanglingToolCalls), strings.Join(rep.DanglingToolCalls, ", ")),
					Remedy:      fmt.Sprintf("Append TOOL_OUTCOME_UNKNOWN results via 'indirect-code sessions repair %s --close-dangling-tools'.", sid),
					Recommended: rec,
					Fields:      map[string]string{"sessionId": sid},
				})
			}

			if rep.Status == "running" && !active {
				chk.Status = mergeCheckStatus(chk.Status, "warning")
				hasRecommendedFixes = true
				hasSafeRepair = true
				repairReq.ResetStatus = true
				chk.Issues = append(chk.Issues, doctorIssue{
					Severity:    "warning",
					Code:        "session_stuck_running",
					Cause:       fmt.Sprintf("session %s status is stuck in 'running' while inactive", sid),
					Remedy:      fmt.Sprintf("Reset status to 'idle' via 'indirect-code sessions repair %s --reset-status'.", sid),
					Recommended: true,
					Fields:      map[string]string{"sessionId": sid},
				})
			}

			if canMutate && hasSafeRepair && !active {
				applySessionRepair := func() {
					if _, berr := ensureBackupDir(); berr == nil {
						rres := repairSessionOnDisk(rootDir, dataDir, sid, false, repairReq)
						if rres.OK && rres.Changed {
							for _, act := range rres.Actions {
								report.AppliedFixes = append(report.AppliedFixes, fmt.Sprintf("session %s: %s", sid, act))
							}
						}
					}
				}
				if sessionLock != nil {
					release, nowActive := sessionLock(sid)
					if nowActive {
						if release != nil {
							release()
						}
					} else {
						func() {
							if release != nil {
								defer release()
							}
							applySessionRepair()
						}()
					}
				} else {
					applySessionRepair()
				}
			}
		}

		// Scan runners/*.state.json for invalid or dead orphan runner states.
		states, invalidRunners := runner.ScanStates(rootDir)
		for _, badName := range invalidRunners {
			if badName == "runners" {
				continue
			}
			hasRecommendedFixes = true
			chk.Status = mergeCheckStatus(chk.Status, "warning")
			chk.Issues = append(chk.Issues, doctorIssue{
				Severity:    "warning",
				Code:        "runner_state_invalid",
				Cause:       fmt.Sprintf("unreadable runner state file runners/%s", badName),
				Remedy:      "Back up and remove invalid runner state file (automatic with --fix).",
				Recommended: true,
				Fields:      map[string]string{"file": badName},
			})
			if canMutate {
				p := filepath.Join(runner.RunnersDir(rootDir), badName)
				if berr := backupFile(p, filepath.Join("runners", badName)); berr == nil {
					if rerr := os.Remove(p); rerr == nil {
						report.AppliedFixes = append(report.AppliedFixes, "removed invalid runner state runners/"+badName)
					}
				}
			}
		}
		for _, rSt := range states {
			if isRunnerStateAlive(rSt) {
				continue
			}
			isOrphanDead := !rSt.Terminal() || (rSt.SessionID != "" && !knownSessions[rSt.SessionID] && !truncated)
			if !isOrphanDead {
				continue
			}
			hasRecommendedFixes = true
			chk.Status = mergeCheckStatus(chk.Status, "warning")
			chk.Issues = append(chk.Issues, doctorIssue{
				Severity:    "warning",
				Code:        "runner_orphan_dead",
				Cause:       fmt.Sprintf("orphan dead runner %s (session=%s, pid=%d, status=%s)", rSt.JobID, rSt.SessionID, rSt.PID, rSt.Status),
				Remedy:      "Back up and remove dead orphan runner state file (automatic with --fix; preserves runners/out logs).",
				Recommended: true,
				Fields:      map[string]string{"jobId": rSt.JobID, "sessionId": rSt.SessionID},
			})
			if canMutate {
				sp := runner.StatePath(rootDir, rSt.JobID)
				dp := runner.DispositionPath(rootDir, rSt.JobID)
				if berr := backupFile(sp, filepath.Join("runners", filepath.Base(sp))); berr == nil {
					if _, derr := os.Stat(dp); derr == nil {
						_ = backupFile(dp, filepath.Join("runners", filepath.Base(dp)))
						_ = os.Remove(dp)
					}
					if rerr := os.Remove(sp); rerr == nil {
						report.AppliedFixes = append(report.AppliedFixes, "removed dead orphan runner state "+filepath.Base(sp))
					}
				}
			}
		}

		if len(chk.Issues) == 0 {
			extra := ""
			if truncated {
				extra = fmt.Sprintf(" (bounded to first %d)", doctorMaxSessionScan)
			}
			chk.Summary = fmt.Sprintf("%d session(s) and %d runner state(s) healthy%s", len(sessionIDs), len(states), extra)
		} else {
			chk.Summary = fmt.Sprintf("%d session/runner issue(s) across %d session(s)", len(chk.Issues), len(sessionIDs))
		}
		chk.DurationMs = time.Since(t0).Milliseconds()
		report.Checks = append(report.Checks, chk)
	}

	_ = loadedCfg
	if backupDir != "" {
		report.BackupDir = backupDir
	}

	// Sort checks: fail first, then warning, then ok (stable within each tier).
	sort.SliceStable(report.Checks, func(i, j int) bool {
		return doctorStatusRank(report.Checks[i].Status) < doctorStatusRank(report.Checks[j].Status)
	})

	for _, c := range report.Checks {
		report.OverallStatus = mergeCheckStatus(report.OverallStatus, c.Status)
	}

	switch {
	case dryRun && hasRecommendedFixes:
		report.NextStep = "Run 'indirect-code doctor --fix' to apply safe recommended repairs with automatic backups."
	case canMutate && len(report.AppliedFixes) > 0:
		report.NextStep = "Re-run 'indirect-code doctor' to verify all safe issues are resolved."
	case !fix && hasRecommendedFixes:
		report.NextStep = "Run 'indirect-code doctor --dry-run' to preview safe repairs, or 'indirect-code doctor --fix' to apply them."
	case report.OverallStatus != "ok" && len(report.Checks) > 0:
		first := report.Checks[0]
		if first.Remediation != "" {
			report.NextStep = first.Remediation
		} else if len(first.Issues) > 0 && first.Issues[0].Remedy != "" {
			report.NextStep = first.Issues[0].Remedy
		}
	}
	return report
}

func collectAllSessionIDsBounded(dataDir string, maxCount int) ([]string, bool) {
	sessDir := filepath.Join(dataDir, "sessions")
	entries, err := os.ReadDir(sessDir)
	if err != nil {
		return nil, false
	}
	seen := map[string]bool{}
	var ids []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		var sid string
		if e.IsDir() {
			sid = name
		} else if strings.HasSuffix(name, ".wal.jsonl") {
			sid = strings.TrimSuffix(name, ".wal.jsonl")
		} else if strings.HasSuffix(name, ".jsonl") {
			sid = strings.TrimSuffix(name, ".jsonl")
		} else {
			continue
		}
		if !validSessionID(sid) || seen[sid] {
			continue
		}
		seen[sid] = true
		ids = append(ids, sid)
	}
	sort.Strings(ids)
	if maxCount > 0 && len(ids) > maxCount {
		return ids[:maxCount], true
	}
	return ids, false
}

func slotLabel(slot string) string {
	if slot == "" {
		return "flat"
	}
	return slot
}

func effectiveAccessLabel(s HarnessSettings) string {
	if s.DefaultAccess != "" {
		return s.DefaultAccess
	}
	if s.JailByDefault {
		return "auto"
	}
	return "full"
}

// ---- `status`, `paths`, `doctor`, `logs` CLI handlers ----

func (c *cliContext) runStatus(args []string) int {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			c.println("Usage: indirect-code status [--data-dir DIR] [--json]")
			return 0
		}
		return c.fail(1, "unknown_flag", fmt.Sprintf("unknown option %q for status", a), "Usage: indirect-code status [--json]")
	}

	if c.ipc != nil {
		var onlineResp map[string]any
		err := c.ipc.doJSON(context.Background(), "GET", "/v1/status", nil, &onlineResp)
		if err == nil && onlineResp != nil {
			if c.jsonMode {
				return c.writeJSON(onlineResp)
			}
			c.printStatusText(onlineResp)
			return 0
		}
		if err != nil {
			fb, code := c.handleIPCErrorOrFallback(err, true)
			if !fb {
				return code
			}
		}
	}

	// Offline status scan.
	st := newDiskStore(c.paths.DataDir)
	sessIDs := st.listSessionIDs()
	projList := loadProjectsOffline(c.paths.DataDir)
	globalPlugins, _ := plugins.LoadDir(filepath.Join(c.paths.RootDir, "plugins"), plugins.ScopeGlobal)
	builtins, _ := builtinSkills()
	diskSkills, skillLoadErrs := skills.LoadWithModules(skillsDir(c.paths.DataDir), builtinSkillSources())
	skillErrCount := len(skillLoadErrs)
	for name := range diskSkills {
		if _, isBuiltin := builtins[name]; isBuiltin {
			skillErrCount++
		}
	}
	mcpCount := 0
	if raw, err := os.ReadFile(filepath.Join(c.paths.RootDir, "mcp_config.json")); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		if parsed, _ := plugins.ParseMCPConfig(raw, "mcp_config.json", false); parsed != nil {
			mcpCount += len(parsed.MCPServers)
		}
	}
	for _, pl := range globalPlugins {
		if pl.MCPConfig != nil {
			mcpCount += len(pl.MCPConfig.MCPServers)
		}
	}

	hostName := ""
	paired := false
	if cfg, err := loadDaemonConfig(c.paths.DataDir); err == nil && cfg != nil {
		hostName = cfg.Name
		paired = strings.TrimSpace(cfg.GatewayURL) != "" && strings.TrimSpace(cfg.HostID) != ""
	}

	payload := map[string]any{
		"ok":       true,
		"online":   false,
		"mode":     "offline",
		"pid":      0,
		"version":  effectiveCLIVersion(),
		"slot":     c.paths.Slot,
		"hostName": hostName,
		"paired":   paired,
		"paths":    c.paths.safePathMap(),
		"counts": map[string]any{
			"projects":    len(projList),
			"sessions":    len(sessIDs),
			"plugins":     len(globalPlugins),
			"mcps":        mcpCount,
			"skills":      len(builtins) + len(diskSkills),
			"skillErrors": skillErrCount,
		},
	}
	if c.jsonMode {
		return c.writeJSON(payload)
	}
	c.printStatusText(payload)
	return 0
}

func (c *cliContext) printStatusText(m map[string]any) {
	online, _ := m["online"].(bool)
	state := "offline"
	if online {
		state = "online"
	}
	c.printf("Indirect Code Daemon: %s\n", state)
	if v, ok := m["version"].(string); ok && v != "" {
		c.printf("  Version:  %s\n", v)
	}
	if pid, ok := m["pid"]; ok && fmt.Sprint(pid) != "0" && fmt.Sprint(pid) != "" {
		c.printf("  PID:      %v\n", pid)
	}
	if slot, ok := m["slot"].(string); ok && slot != "" {
		c.printf("  Slot:     %s\n", slot)
	}
	if hn, ok := m["hostName"].(string); ok && hn != "" {
		c.printf("  Host:     %s\n", hn)
	}
	if pm, ok := m["paths"].(map[string]string); ok {
		c.printf("  Root:     %s\n", pm["root"])
		slotDir := pm["slot"]
		if slotDir == "" {
			slotDir = pm["slotDir"]
		}
		if slotDir == "" {
			slotDir = pm["dataDir"]
		}
		c.printf("  DataDir:  %s\n", slotDir)
	} else if pmAny, ok := m["paths"].(map[string]any); ok {
		c.printf("  Root:     %v\n", pmAny["root"])
		slotDir := pmAny["slot"]
		if slotDir == nil || fmt.Sprint(slotDir) == "" {
			slotDir = pmAny["slotDir"]
		}
		if slotDir == nil || fmt.Sprint(slotDir) == "" {
			slotDir = pmAny["dataDir"]
		}
		c.printf("  DataDir:  %v\n", slotDir)
	}
	if cnt, ok := m["counts"].(map[string]any); ok {
		c.printf("  Counts:   projects=%v sessions=%v plugins=%v mcps=%v skills=%v skillErrors=%v\n",
			cnt["projects"], cnt["sessions"], cnt["plugins"], cnt["mcps"], cnt["skills"], cnt["skillErrors"])
	}
}

func (c *cliContext) runPaths(args []string) int {
	var key string
	for _, a := range args {
		if a == "-h" || a == "--help" {
			c.println("Usage: indirect-code paths [root|slot|config|sessions|skills|plugins|logs|backups|brain] [--json]")
			return 0
		}
		if strings.HasPrefix(a, "-") {
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown option %q for paths", a), "")
		}
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(a))
		}
	}

	pm := c.paths.safePathMap()
	if key != "" {
		val, ok := pm[key]
		if !ok {
			allowed := []string{"root", "slot", "config", "sessions", "skills", "plugins", "logs", "backups", "brain"}
			return c.fail(1, "unknown_path", fmt.Sprintf("unknown or restricted path key %q", key), "Allowed keys: "+strings.Join(allowed, ", "))
		}
		if c.jsonMode {
			return c.writeJSON(map[string]any{
				"ok":   true,
				"key":  key,
				"path": val,
			})
		}
		c.println(val)
		return 0
	}

	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":    true,
			"slot":  c.paths.Slot,
			"paths": pm,
		})
	}
	order := []string{"root", "slot", "config", "sessions", "skills", "plugins", "logs", "backups", "brain"}
	for _, k := range order {
		c.printf("%-10s %s\n", k+":", pm[k])
	}
	return 0
}

func (c *cliContext) runDoctor(args []string) int {
	var fix, dryRun bool
	for _, a := range args {
		switch a {
		case "--fix":
			fix = true
		case "--dry-run":
			dryRun = true
		case "-h", "--help":
			c.println("Usage: indirect-code doctor [--dry-run] [--fix] [--data-dir DIR] [--json]")
			return 0
		default:
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown option %q for doctor", a), "Usage: indirect-code doctor [--dry-run] [--fix] [--json]")
		}
	}

	renderReport := func(rep doctorReport) int {
		exitCode := 0
		if rep.OverallStatus == "fail" {
			exitCode = 1
		}
		if c.jsonMode {
			if code := c.writeJSON(rep); code != 0 {
				return code
			}
			return exitCode
		}
		c.printf("Indirect Code Doctor (%s) — overall: %s\n", rep.Mode, strings.ToUpper(rep.OverallStatus))
		c.printf("  Root:    %s\n", rep.RootDir)
		c.printf("  DataDir: %s\n", rep.DataDir)
		for _, chk := range rep.Checks {
			c.printf("  [%-7s] %-10s %s (%dms)\n", strings.ToUpper(chk.Status), chk.ID, chk.Summary, chk.DurationMs)
			for _, iss := range chk.Issues {
				recTag := ""
				if iss.Recommended {
					recTag = " [auto-fixable]"
				}
				c.printf("            - (%s) %s: %s%s\n", iss.Severity, iss.Code, iss.Cause, recTag)
				if iss.Remedy != "" {
					c.printf("              remedy: %s\n", iss.Remedy)
				}
			}
		}
		if len(rep.AppliedFixes) > 0 {
			if rep.BackupDir != "" {
				c.printf("Applied fixes (backup: %s):\n", rep.BackupDir)
			} else {
				c.println("Applied fixes:")
			}
			for _, f := range rep.AppliedFixes {
				c.printf("  - %s\n", f)
			}
		}
		if rep.NextStep != "" {
			c.printf("Next: %s\n", rep.NextStep)
		}
		return exitCode
	}

	if c.ipc != nil {
		var rep doctorReport
		err := c.ipc.doJSON(context.Background(), "POST", "/v1/doctor", map[string]any{
			"fix":    fix,
			"dryRun": dryRun,
		}, &rep)
		if err == nil && rep.SchemaVersion > 0 {
			return renderReport(rep)
		}
		if err != nil {
			fb, code := c.handleIPCErrorOrFallback(err, true)
			if !fb {
				return code
			}
		}
	}

	if fix && !dryRun {
		lockPath := filepath.Join(c.paths.RootDir, adminIPCOfflineLockName)
		hadStaleLock, _, _ := isOfflineLockStale(lockPath)
		return c.withOfflineWriteLock(func() int {
			rep := runDoctorOnDisk(c.paths.RootDir, c.paths.DataDir, c.paths.Slot, false, nil, nil, true, false)
			if hadStaleLock {
				already := false
				for _, f := range rep.AppliedFixes {
					if strings.Contains(f, adminIPCOfflineLockName) {
						already = true
						break
					}
				}
				if !already {
					rep.AppliedFixes = append([]string{"removed stale " + adminIPCOfflineLockName}, rep.AppliedFixes...)
				}
			}
			return renderReport(rep)
		})
	}
	rep := runDoctorOnDisk(c.paths.RootDir, c.paths.DataDir, c.paths.Slot, false, nil, nil, fix, dryRun)
	return renderReport(rep)
}

func (c *cliContext) runLogs(args []string) int {
	source := "daemon"
	lines := tailLogDefaultLines
	grepPat := ""

	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--source" && i+1 < len(args):
			i++
			source = args[i]
		case strings.HasPrefix(a, "--source="):
			source = strings.TrimPrefix(a, "--source=")
		case a == "--lines" && i+1 < len(args):
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n <= 0 {
				return c.fail(1, "invalid_flag", "--lines must be a positive integer", "")
			}
			lines = n
		case strings.HasPrefix(a, "--lines="):
			n, err := strconv.Atoi(strings.TrimPrefix(a, "--lines="))
			if err != nil || n <= 0 {
				return c.fail(1, "invalid_flag", "--lines must be a positive integer", "")
			}
			lines = n
		case a == "--grep" && i+1 < len(args):
			i++
			grepPat = args[i]
		case strings.HasPrefix(a, "--grep="):
			grepPat = strings.TrimPrefix(a, "--grep=")
		case a == "-h" || a == "--help":
			c.println("Usage: indirect-code logs [--source daemon|install|boot] [--lines N] [--grep PAT] [--json]")
			return 0
		default:
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown option %q for logs", a), "")
		}
	}

	if c.ipc != nil {
		q := url.Values{}
		q.Set("source", source)
		q.Set("lines", strconv.Itoa(lines))
		if grepPat != "" {
			q.Set("grep", grepPat)
		}
		var onlineResp struct {
			OK     bool     `json:"ok"`
			Source string   `json:"source"`
			Path   string   `json:"path"`
			Lines  []string `json:"lines"`
		}
		err := c.ipc.doJSON(context.Background(), "GET", "/v1/logs?"+q.Encode(), nil, &onlineResp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(onlineResp)
			}
			for _, ln := range onlineResp.Lines {
				c.println(ln)
			}
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	logLines, logPath, err := tailRedactedLog(c.paths.RootDir, source, lines, grepPat)
	if err != nil {
		return c.fail(1, "logs_error", err.Error(), "")
	}
	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":     true,
			"source": source,
			"path":   logPath,
			"count":  len(logLines),
			"lines":  logLines,
		})
	}
	for _, ln := range logLines {
		c.println(ln)
	}
	return 0
}
