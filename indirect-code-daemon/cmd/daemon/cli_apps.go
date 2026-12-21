package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"indirect/indirect-code-daemon/packages/apps"
)

func (c *cliContext) runApps(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		c.printAppsHelp()
		return 0
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "list", "ls":
		return c.runAppsList(rest)
	case "inspect", "show":
		return c.runAppsInspect(rest)
	case "start":
		return c.runAppsLifecycle(rest, "start")
	case "stop":
		return c.runAppsLifecycle(rest, "stop")
	case "restart":
		return c.runAppsLifecycle(rest, "restart")
	case "logs":
		return c.runAppsLogs(rest)
	case "doctor":
		return c.runAppsDoctor(rest)
	case "delete", "rm":
		return c.runAppsDelete(rest)
	default:
		return c.fail(1, "unknown_subcommand", fmt.Sprintf("unknown apps subcommand %q", sub), "Run 'indirect-code apps --help'")
	}
}

func (c *cliContext) printAppsHelp() {
	c.println("Usage: indirect-code apps <subcommand> [options]")
	c.println("")
	c.println("Subcommands:")
	c.println("  list [--json]                     List Personal Apps on this host")
	c.println("  inspect <id> [--json]             Inspect an app's manifest, capabilities, status, and files")
	c.println("  start <id> [--json]               Start an app's backend server (requires running daemon)")
	c.println("  stop <id> [--json]                Stop an app's backend server (requires running daemon)")
	c.println("  restart <id> [--json]             Restart an app's backend server (requires running daemon)")
	c.println("  logs <id> [--tail N] [--clear]    Read (or clear) an app's backend logs")
	c.println("  doctor [--json]                   Diagnose Personal Apps storage, manifests, and runtime health")
	c.println("  delete <id> [--yes] [--json]      Delete an app and its linked builder session")
}

func (c *cliContext) runAppsList(args []string) int {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			c.printAppsHelp()
			return 0
		}
		return c.fail(1, "unknown_flag", fmt.Sprintf("unknown option %q", a), "")
	}
	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "GET", "/v1/apps", nil, &resp)
		if err == nil && resp != nil {
			if c.jsonMode {
				resp["mode"] = "online"
				return c.writeJSON(resp)
			}
			items, _ := resp["apps"].([]any)
			if len(items) == 0 {
				c.println("No Personal Apps installed.")
				return 0
			}
			for _, raw := range items {
				m, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				id := stringField(m, "id")
				name := stringField(m, "name")
				phase := stringField(m, "phase")
				status := stringField(m, "runtimeStatus")
				if status == "" {
					status = "idle"
				}
				mode := stringField(m, "backendMode")
				pending, _ := m["pendingApproval"].(bool)
				extra := ""
				if pending {
					extra = " [pending-approval]"
				}
				c.printf("%-24s %-24s phase=%-8s status=%-9s backend=%s%s\n", id, name, phase, status, mode, extra)
			}
			return 0
		}
		if err != nil {
			fb, code := c.handleIPCErrorOrFallback(err, true)
			if !fb {
				return code
			}
		}
	}

	st := apps.NewStore(c.paths.DataDir)
	list, err := st.ListApps()
	if err != nil {
		return c.fail(1, "apps_list_failed", err.Error(), "")
	}
	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":    true,
			"mode":  "offline",
			"apps":  list,
			"count": len(list),
		})
	}
	if len(list) == 0 {
		c.println("No Personal Apps installed.")
		return 0
	}
	for _, rec := range list {
		status := string(rec.RuntimeStatus)
		if status == "" {
			status = "stopped"
		}
		extra := ""
		if rec.PendingApproval {
			extra = " [pending-approval]"
		}
		c.printf("%-24s %-24s phase=%-8s status=%-9s backend=%s%s\n", rec.ID, rec.Manifest.Name, rec.Phase, status, rec.Manifest.Backend.Mode, extra)
	}
	return 0
}

func (c *cliContext) runAppsInspect(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		c.printAppsHelp()
		return 0
	}
	appID := strings.TrimSpace(args[0])
	if err := apps.ValidateAppID(appID); err != nil {
		return c.fail(1, "invalid_app_id", err.Error(), "")
	}
	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "GET", "/v1/apps/"+url.PathEscape(appID), nil, &resp)
		if err == nil && resp != nil {
			if c.jsonMode {
				resp["mode"] = "online"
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

	st := apps.NewStore(c.paths.DataDir)
	rec, err := st.LoadApp(appID)
	if err != nil {
		if os.IsNotExist(err) {
			return c.fail(1, "not_found", fmt.Sprintf("app %q not found", appID), "Run 'indirect-code apps list' to see installed apps.")
		}
		return c.fail(1, "load_failed", err.Error(), "")
	}
	appDir, _ := st.AppDir(appID)
	out := map[string]any{
		"ok":    true,
		"mode":  "offline",
		"app":   rec,
		"dir":   appDir,
		"files": listAppSourceFiles(appDir),
	}
	if c.jsonMode {
		return c.writeJSON(out)
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	c.println(string(b))
	return 0
}

func (c *cliContext) runAppsLifecycle(args []string, action string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		c.printAppsHelp()
		return 0
	}
	appID := strings.TrimSpace(args[0])
	if err := apps.ValidateAppID(appID); err != nil {
		return c.fail(1, "invalid_app_id", err.Error(), "")
	}
	if c.ipc == nil {
		return c.fail(1, "daemon_offline", fmt.Sprintf("cannot %s app %q while daemon is offline", action, appID), "Start the daemon with 'indirect-code' first.")
	}
	var resp map[string]any
	err := c.ipc.doJSON(context.Background(), "POST", "/v1/apps/"+url.PathEscape(appID)+"/"+action, nil, &resp)
	if err != nil {
		_, code := c.handleIPCErrorOrFallback(err, false)
		return code
	}
	if c.jsonMode {
		return c.writeJSON(resp)
	}
	status := stringField(resp, "runtimeStatus")
	if status == "" {
		status = action + "ed"
	}
	c.printf("App %s: %s\n", appID, status)
	return 0
}

func (c *cliContext) runAppsLogs(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		c.printAppsHelp()
		return 0
	}
	var (
		appID     string
		tail      = 200
		clearLogs bool
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-h" || a == "--help":
			c.printAppsHelp()
			return 0
		case a == "--clear":
			clearLogs = true
		case a == "--tail" || a == "-n":
			if i+1 >= len(args) {
				return c.fail(1, "missing_value", fmt.Sprintf("%s requires a number", a), "")
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n <= 0 {
				return c.fail(1, "invalid_tail", fmt.Sprintf("invalid tail value %q", args[i]), "")
			}
			tail = n
		case strings.HasPrefix(a, "--tail="):
			n, err := strconv.Atoi(strings.TrimPrefix(a, "--tail="))
			if err != nil || n <= 0 {
				return c.fail(1, "invalid_tail", fmt.Sprintf("invalid tail value %q", a), "")
			}
			tail = n
		case strings.HasPrefix(a, "-"):
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown option %q", a), "")
		default:
			if appID == "" {
				appID = strings.TrimSpace(a)
			} else {
				return c.fail(1, "unexpected_arg", fmt.Sprintf("unexpected argument %q", a), "")
			}
		}
	}
	if appID == "" {
		return c.fail(1, "missing_app_id", "app id is required", "Usage: indirect-code apps logs <id> [--tail N] [--clear]")
	}
	if err := apps.ValidateAppID(appID); err != nil {
		return c.fail(1, "invalid_app_id", err.Error(), "")
	}

	if c.ipc != nil {
		q := fmt.Sprintf("?tail=%d", tail)
		if clearLogs {
			q += "&clear=1"
		}
		var resp struct {
			OK    bool           `json:"ok"`
			AppID string         `json:"appId"`
			Logs  []apps.LogLine `json:"logs"`
		}
		err := c.ipc.doJSON(context.Background(), "GET", "/v1/apps/"+url.PathEscape(appID)+"/logs"+q, nil, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(map[string]any{
					"ok":    true,
					"mode":  "online",
					"appId": appID,
					"logs":  resp.Logs,
				})
			}
			c.printAppLogLines(resp.Logs, clearLogs)
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	st := apps.NewStore(c.paths.DataDir)
	if clearLogs {
		if err := st.ClearLogs(appID); err != nil {
			return c.fail(1, "clear_logs_failed", err.Error(), "")
		}
		if c.jsonMode {
			return c.writeJSON(map[string]any{"ok": true, "mode": "offline", "appId": appID, "logs": []apps.LogLine{}})
		}
		c.println("Logs cleared.")
		return 0
	}
	lines, err := st.ReadLogs(appID, tail)
	if err != nil {
		return c.fail(1, "logs_failed", err.Error(), "")
	}
	if lines == nil {
		lines = []apps.LogLine{}
	}
	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":    true,
			"mode":  "offline",
			"appId": appID,
			"logs":  lines,
		})
	}
	c.printAppLogLines(lines, false)
	return 0
}

func (c *cliContext) printAppLogLines(lines []apps.LogLine, cleared bool) {
	if cleared {
		c.println("Logs cleared.")
		return
	}
	if len(lines) == 0 {
		c.println("(no logs)")
		return
	}
	for _, ll := range lines {
		ts := time.UnixMilli(ll.TS).UTC().Format(time.RFC3339)
		lvl := strings.ToUpper(strings.TrimSpace(ll.Level))
		if lvl == "" {
			lvl = "INFO"
		}
		c.printf("[%s] [%s] %s\n", ts, lvl, ll.Message)
	}
}

func (c *cliContext) runAppsDoctor(args []string) int {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			c.printAppsHelp()
			return 0
		}
		return c.fail(1, "unknown_flag", fmt.Sprintf("unknown option %q", a), "")
	}
	var rep appDoctorReport
	mode := "offline"
	if c.ipc != nil {
		err := c.ipc.doJSON(context.Background(), "GET", "/v1/apps/doctor", nil, &rep)
		if err == nil {
			mode = "online"
		} else {
			fb, code := c.handleIPCErrorOrFallback(err, true)
			if !fb {
				return code
			}
			rep = diagnoseApps(c.paths.DataDir, nil)
		}
	} else {
		rep = diagnoseApps(c.paths.DataDir, nil)
	}

	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":      rep.OK,
			"mode":    mode,
			"healthy": rep.Healthy,
			"appsDir": rep.AppsDir,
			"total":   rep.Total,
			"running": rep.Running,
			"issues":  rep.Issues,
		})
	}
	state := "healthy"
	if !rep.Healthy {
		state = "issues found"
	}
	c.printf("Apps Doctor (%s): %s — %d apps (%d running), %d issues\n", mode, state, rep.Total, rep.Running, len(rep.Issues))
	c.printf("Directory: %s\n", rep.AppsDir)
	for _, iss := range rep.Issues {
		prefix := strings.ToUpper(iss.Severity)
		if iss.AppID != "" {
			c.printf("  [%s] %s (%s): %s\n", prefix, iss.AppID, iss.Code, iss.Message)
		} else {
			c.printf("  [%s] (%s): %s\n", prefix, iss.Code, iss.Message)
		}
	}
	if !rep.Healthy {
		return 1
	}
	return 0
}

func (c *cliContext) runAppsDelete(args []string) int {
	var (
		appID string
		yes   bool
	)
	for _, a := range args {
		switch a {
		case "-h", "--help":
			c.printAppsHelp()
			return 0
		case "--yes", "-y":
			yes = true
		default:
			if strings.HasPrefix(a, "-") {
				return c.fail(1, "unknown_flag", fmt.Sprintf("unknown option %q", a), "")
			}
			if appID == "" {
				appID = strings.TrimSpace(a)
			} else {
				return c.fail(1, "unexpected_arg", fmt.Sprintf("unexpected argument %q", a), "")
			}
		}
	}
	if appID == "" {
		return c.fail(1, "missing_app_id", "app id is required", "Usage: indirect-code apps delete <id> --yes")
	}
	if err := apps.ValidateAppID(appID); err != nil {
		return c.fail(1, "invalid_app_id", err.Error(), "")
	}
	if !yes {
		return c.fail(2, "confirmation_required", fmt.Sprintf("deleting app %q removes all app code, data, and linked conversation", appID), fmt.Sprintf("Re-run with 'indirect-code apps delete %s --yes'", appID))
	}

	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "DELETE", "/v1/apps/"+url.PathEscape(appID), nil, &resp)
		if err == nil {
			if c.jsonMode {
				resp["mode"] = "online"
				return c.writeJSON(resp)
			}
			c.printf("Deleted app %s.\n", appID)
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	st := apps.NewStore(c.paths.DataDir)
	rec, err := st.LoadApp(appID)
	if err != nil {
		if os.IsNotExist(err) {
			return c.fail(1, "not_found", fmt.Sprintf("app %q not found", appID), "")
		}
		return c.fail(1, "load_failed", err.Error(), "")
	}
	if apps.IsBuiltinAppID(appID) {
		if err := apps.MarkBuiltinDismissed(st, appID); err != nil {
			return c.fail(1, "dismiss_failed", err.Error(), "")
		}
	}
	if err := st.DeleteApp(appID); err != nil {
		return c.fail(1, "delete_failed", err.Error(), "")
	}
	if rec != nil && rec.SessionID != "" {
		_ = newDiskStore(c.paths.DataDir).v2.PurgeSession(c.paths.RootDir, rec.SessionID)
	}
	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":      true,
			"mode":    "offline",
			"appId":   appID,
			"deleted": true,
		})
	}
	c.printf("Deleted app %s (offline).\n", appID)
	return 0
}
