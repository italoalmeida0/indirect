package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
)

type cliContext struct {
	stdin           io.Reader
	stdout          io.Writer
	stderr          io.Writer
	jsonMode        bool
	explicitDataDir bool
	dataDirFlag     string
	paths           cliResolvedPaths
	ipc             *adminIPCClient
	ipcDesc         *adminIPCDescriptor
	brokenPipe      bool
}

func isBrokenPipeErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.EPIPE) || errors.Is(err, io.ErrClosedPipe) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "pipe is being closed") ||
		strings.Contains(msg, "pipe has been ended")
}

func (c *cliContext) writeRaw(b []byte) {
	if c.brokenPipe || len(b) == 0 {
		return
	}
	if _, err := c.stdout.Write(b); err != nil && isBrokenPipeErr(err) {
		c.brokenPipe = true
	}
}

func (c *cliContext) printf(format string, args ...any) {
	if c.brokenPipe {
		return
	}
	if _, err := fmt.Fprintf(c.stdout, format, args...); err != nil && isBrokenPipeErr(err) {
		c.brokenPipe = true
	}
}

func (c *cliContext) println(s string) {
	c.printf("%s\n", s)
}

func marshalCLIJSONIndent(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (c *cliContext) writeJSON(v any) int {
	if c.brokenPipe {
		return 0
	}
	raw, err := marshalCLIJSONIndent(v)
	if err != nil {
		return c.fail(1, "json_encode_error", err.Error(), "")
	}
	c.writeRaw(raw)
	return 0
}

func (c *cliContext) fail(exitCode int, code, msg, nextStep string) int {
	if exitCode == 0 {
		exitCode = 1
	}
	cleanMsg := redactSecretLine(msg)
	if c.jsonMode {
		env := adminIPCError{
			OK:       false,
			Code:     code,
			Error:    cleanMsg,
			NextStep: nextStep,
			ExitCode: exitCode,
		}
		_ = c.writeJSON(env)
		if c.brokenPipe {
			return 0
		}
		return exitCode
	}
	_, _ = fmt.Fprintf(c.stderr, "Error (%s): %s\n", code, cleanMsg)
	if nextStep != "" {
		_, _ = fmt.Fprintf(c.stderr, "Next: %s\n", nextStep)
	}
	return exitCode
}

var cliSubcommands = map[string]string{
	"help":     "help",
	"cli-help": "help",
	"status":   "status",
	"paths":    "paths",
	"doctor":   "doctor",
	"config":   "config",
	"sessions": "sessions",
	"session":  "sessions",
	"plugins":  "plugins",
	"plugin":   "plugins",
	"mcp":      "mcp",
	"skills":   "skills",
	"skill":    "skills",
	"projects": "projects",
	"project":  "projects",
	"apps":     "apps",
	"app":      "apps",
	"logs":     "logs",
	"docs":     "docs",
}

// maybeRunCLI inspects os.Args[1:] and executes operator/harness CLI
// subcommands when matched. Pure daemon, boot, worker, runner, shell, and JS
// invocations ALWAYS return (false, 0) untouched.
func maybeRunCLI(args []string) (handled bool, exitCode int) {
	return runCLIWithIO(args, os.Stdin, os.Stdout, os.Stderr)
}

func runCLIWithIO(args []string, stdin io.Reader, stdout, stderr io.Writer) (handled bool, exitCode int) {
	if len(args) == 0 {
		return false, 0
	}

	// Single --help / -h prints unified boot + CLI usage cleanly.
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		c := &cliContext{stdin: stdin, stdout: stdout, stderr: stderr}
		c.printTopHelp()
		if c.brokenPipe {
			return true, 0
		}
		return true, 0
	}

	// Parse ONLY safe leading CLI global flags (--data-dir, --json) before
	// checking for a known CLI subcommand. Any other leading flag (such as
	// --worker, --stop, --connect, --version, --check-only, --runner, --sh,
	// --js, or bare --data-dir with no subcommand) falls through untouched!
	var (
		dataDirFlag string
		jsonMode    bool
		idx         int
	)
	for idx < len(args) {
		a := args[idx]
		switch {
		case a == "--json" || a == "-json":
			jsonMode = true
			idx++
		case a == "--data-dir" || a == "-data-dir":
			if idx+1 >= len(args) {
				return false, 0
			}
			dataDirFlag = args[idx+1]
			idx += 2
		case strings.HasPrefix(a, "--data-dir="):
			dataDirFlag = strings.TrimPrefix(a, "--data-dir=")
			idx++
		case strings.HasPrefix(a, "-data-dir="):
			dataDirFlag = strings.TrimPrefix(a, "-data-dir=")
			idx++
		default:
			goto checkSubcommand
		}
	}

checkSubcommand:
	if idx >= len(args) {
		return false, 0
	}
	canonCmd, ok := cliSubcommands[strings.ToLower(args[idx])]
	if !ok {
		return false, 0
	}
	subArgs := args[idx+1:]

	// Extract trailing global flags (--json, --data-dir) appearing BEFORE `--`
	// so `indirect-code status --json --data-dir X` works naturally while
	// `indirect-code mcp add foo -- node server.js --json` preserves `--json`
	// for the stdio command!
	cleanedSubArgs := make([]string, 0, len(subArgs))
	for i := 0; i < len(subArgs); i++ {
		a := subArgs[i]
		if a == "--" {
			cleanedSubArgs = append(cleanedSubArgs, subArgs[i:]...)
			break
		}
		switch {
		case a == "--json" || a == "-json":
			jsonMode = true
		case (a == "--data-dir" || a == "-data-dir") && i+1 < len(subArgs):
			i++
			dataDirFlag = subArgs[i]
		case strings.HasPrefix(a, "--data-dir="):
			dataDirFlag = strings.TrimPrefix(a, "--data-dir=")
		case strings.HasPrefix(a, "-data-dir="):
			dataDirFlag = strings.TrimPrefix(a, "-data-dir=")
		default:
			cleanedSubArgs = append(cleanedSubArgs, a)
		}
	}

	c := &cliContext{
		stdin:           stdin,
		stdout:          stdout,
		stderr:          stderr,
		jsonMode:        jsonMode,
		explicitDataDir: strings.TrimSpace(dataDirFlag) != "",
		dataDirFlag:     dataDirFlag,
	}

	// Commands that never touch the daemon IPC or data dir can run immediately.
	switch canonCmd {
	case "help":
		code := c.runHelp(cleanedSubArgs)
		if c.brokenPipe {
			return true, 0
		}
		return true, code
	case "docs":
		code := c.runDocs(cleanedSubArgs)
		if c.brokenPipe {
			return true, 0
		}
		return true, code
	}

	// Resolve paths and discover live daemon Admin IPC (verifying PID liveness
	// before sending any bearer token).
	c.paths = resolveCLIPaths(c.dataDirFlag)
	if cl, desc, err := discoverAdminIPC(c.paths, c.explicitDataDir); err == nil && cl != nil {
		c.ipc = cl
		c.ipcDesc = desc
		// Adopt authoritative root/slot/dataDir from live descriptor when no
		// explicit --data-dir override was supplied.
		if !c.explicitDataDir && desc != nil && desc.RootDir != "" && desc.DataDir != "" {
			c.paths = cliResolvedPaths{
				RootDir: desc.RootDir,
				DataDir: desc.DataDir,
				Slot:    desc.Slot,
			}
		}
	}

	var code int
	switch canonCmd {
	case "status":
		code = c.runStatus(cleanedSubArgs)
	case "paths":
		code = c.runPaths(cleanedSubArgs)
	case "doctor":
		code = c.runDoctor(cleanedSubArgs)
	case "logs":
		code = c.runLogs(cleanedSubArgs)
	case "config":
		code = c.runConfig(cleanedSubArgs)
	case "sessions":
		code = c.runSessions(cleanedSubArgs)
	case "plugins":
		code = c.runPlugins(cleanedSubArgs)
	case "mcp":
		code = c.runMCP(cleanedSubArgs)
	case "skills":
		code = c.runSkills(cleanedSubArgs)
	case "projects":
		code = c.runProjects(cleanedSubArgs)
	case "apps":
		code = c.runApps(cleanedSubArgs)
	default:
		code = c.fail(1, "unknown_command", fmt.Sprintf("unknown command %q", canonCmd), "Run 'indirect-code help'")
	}

	if c.brokenPipe {
		return true, 0
	}
	return true, code
}

func (c *cliContext) runHelp(args []string) int {
	if len(args) > 0 {
		if canon, ok := cliSubcommands[strings.ToLower(args[0])]; ok {
			switch canon {
			case "docs":
				c.printDocsHelp()
				return 0
			case "config":
				c.printConfigHelp()
				return 0
			case "sessions":
				c.printSessionsHelp()
				return 0
			case "plugins":
				c.printPluginsHelp()
				return 0
			case "mcp":
				c.printMCPHelp()
				return 0
			case "skills":
				c.printSkillsHelp()
				return 0
			case "projects":
				c.printProjectsHelp()
				return 0
			case "apps":
				c.printAppsHelp()
				return 0
			}
		}
	}
	c.printTopHelp()
	return 0
}

func (c *cliContext) printTopHelp() {
	c.printf("indirect-code (%s) — Indirect Code Daemon & Operator CLI\n\n", effectiveCLIVersion())
	c.println("Usage:")
	c.println("  indirect-code [daemon-flags]                  Start and supervise the local daemon")
	c.println("  indirect-code [--data-dir DIR] [--json] <command> [args...]")
	c.println("")
	c.println("Daemon / Boot Flags:")
	c.println("  --connect URL      Pair host with gateway using connect URL")
	c.println("  --name NAME        Host display name")
	c.println("  --data-dir DIR     Path to Indirect Code root/data directory")
	c.println("  --stop             Stop the running daemon")
	c.println("  --check-only       Run checkup + migrations + verify and exit")
	c.println("  --migrate-only     Run pending storage migrations and exit")
	c.println("  --verify-only      Verify storage integrity and exit")
	c.println("  --version          Print version and exit")
	c.println("")
	c.println("CLI Subcommands:")
	c.println("  status             Show daemon online/offline status, PID, paths, and counts")
	c.println("  paths [KEY]        Print safe installation paths (root|slot|config|sessions|apps|skills|plugins|logs|backups|brain)")
	c.println("  doctor             Run 6-subsystem diagnostics (--dry-run, --fix)")
	c.println("  logs               Tail secret-redacted daemon/install/boot logs")
	c.println("  config             Inspect, validate, and edit safe config.json settings")
	c.println("  sessions           List, show, inspect, backup, repair, export, or delete sessions")
	c.println("  plugins            List, show, validate, scaffold, install, toggle, set-var, uninstall, or reload plugins")
	c.println("  mcp                List, show, add, update, remove, toggle, test, or reload MCP servers")
	c.println("  skills             List, show, inspect builtins, validate (QuickJS), create, delete, or reload skills")
	c.println("  projects           List, add, or remove registered workspace projects")
	c.println("  apps               List, inspect, start, stop, restart, check logs, diagnose, or delete Personal Apps")
	c.println("  docs [TOPIC]       Read embedded always-in-sync documentation (list|<topic> [--outline|--section])")
	c.println("  help [COMMAND]     Show help for a command")
	c.println("")
	c.println("Exit Codes: 0 = ok, 1 = error, 2 = human action required (OAuth sign-in, active turn lock, confirmation)")
}
