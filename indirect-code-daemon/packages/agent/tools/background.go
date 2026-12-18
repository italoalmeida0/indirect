package tools

import (
	"os"
	"strconv"
	"strings"
	"time"

	"indirect/indirect-code-daemon/packages/core"
)

// AutoBackgroundAfter is the fixed threshold after which a still-running
// bash/exec_script execution detaches into a background job: the tool returns a
// placeholder immediately and the result is delivered when the process
// finishes (a system-reminder into the live turn, or a wake-up turn when the
// turn already ended). Fixed by design — no setting exposes it. Tests may
// override it; production code must not.
var AutoBackgroundAfter = autoBackgroundAfter()

func autoBackgroundAfter() time.Duration {
	if raw := os.Getenv("ICD_AUTOBG_AFTER"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return 45 * time.Second
}

// BgLabelMax mirrors the daemon's job label rule: the first 300
// characters of the bash command (or the exec_script code), + … when cut.
// Notices reference the task exactly the way the card shows it.
const BgLabelMax = 300

// BgSummaryMax caps the human-readable task summary shown in transcript rows
// and background task cards.
const BgSummaryMax = 100

// normalizeTaskSummary trims, collapses internal whitespace (including newlines)
// into single spaces, and caps at BgSummaryMax runes without splitting UTF-8.
func normalizeTaskSummary(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > BgSummaryMax {
		s = string(r[:BgSummaryMax])
	}
	return s
}

// deriveCommandSummary builds a concise fallback task summary from a shell
// command when the caller omitted `summary` and `description`.
func deriveCommandSummary(cmd string) string {
	const maxLen = 60
	for _, rawLine := range strings.Split(cmd, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		norm := normalizeTaskSummary(line)
		if norm == "" {
			continue
		}
		if r := []rune(norm); len(r) > maxLen {
			return strings.TrimSpace(string(r[:maxLen-1])) + "…"
		}
		return norm
	}
	return "Shell command"
}

// deriveScriptSummary builds a concise fallback task summary from JavaScript
// source code when the caller omitted `summary` and `description`.
func deriveScriptSummary(code string, readonly bool) string {
	const maxLen = 60
	for _, rawLine := range strings.Split(code, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "//") {
			comment := normalizeTaskSummary(strings.TrimPrefix(line, "//"))
			if comment != "" {
				if r := []rune(comment); len(r) > maxLen {
					return strings.TrimSpace(string(r[:maxLen-1])) + "…"
				}
				return comment
			}
			continue
		}
		norm := normalizeTaskSummary(line)
		if norm == "" {
			continue
		}
		prefix := "Run script: "
		if readonly {
			prefix = "Read-only script: "
		}
		full := prefix + norm
		if r := []rune(full); len(r) > maxLen {
			return strings.TrimSpace(string(r[:maxLen-1])) + "…"
		}
		return full
	}
	if readonly {
		return "Read-only script"
	}
	return "JavaScript execution"
}

// ClipLabel keeps the first BgLabelMax characters (+ … when cut).
func ClipLabel(s string) string {
	r := []rune(s)
	if len(r) <= BgLabelMax {
		return s
	}
	return string(r[:BgLabelMax]) + "…"
}

// commandFailed reports whether a finished command's envelope attrs say the
// COMMAND failed (non-zero exit, abort or stop) — the distinction a detached
// job needs to record BgStatusError. Tool misuse (type=error) is a separate
// axis and never reaches this path.
func commandFailed(attrs []core.Attr) bool {
	for _, a := range attrs {
		switch a.Key {
		case "exit":
			if a.Value != "" && a.Value != "0" {
				return true
			}
		case "status":
			if a.Value == "aborted" || a.Value == "stopped" || a.Value == "failed" {
				return true
			}
		}
	}
	return false
}

// SlowHook detaches a long-running command into a background job. kind is
// "bash" or "exec_script". stop is the tool's own force-stop for the detached
// process (process-group kill for bash, context cancel for exec_script) — the
// daemon stores it on the job so bg_cancel can kill the work; nil stop =
// the job can only be marked cancelled, not stopped. The hook registers
// the job and returns its id, the absolute path of the job's .log file (in
// the session's brain scratch space; empty = no log file), a stream
// function the tool calls with every output chunk produced after the
// detach (forwarded live to the frontend row and appended to the .log),
// and a deliver function the tool calls exactly once when the process
// finishes (or is killed). Nil hook = legacy behavior: Execute blocks
// until the command ends.
// BackgroundProcess carries the actual child identity and directly inherited
// output files. No daemon-owned pipe is required for output after a restart.
type BackgroundProcess struct {
	// PID is the actual child pid. Pre-exec fork constraint: the pid can
	// only be known after Start returns (the kernel assigns it during the
	// fork/exec), so no caller may register or write a pidfile before
	// Start succeeds — a job registered earlier could only carry a guessed
	// identity. Registration always happens at/after the Slow() hook call.
	PID     int
	LogPath string
	// JobID is the runner-assigned identity (crash-only tasks): the job
	// exists from spawn in runners/<jobId>.state.json, so the registry
	// reuses this id instead of generating one. "" = legacy direct path.
	JobID string
	// Label is the optional human-readable task summary shown on the
	// background task row. When empty, the daemon falls back to the
	// clipped command/script passed to SlowHook.
	Label string
	// BrainLog is the final log destination (the runner COPIES the live
	// log there at terminal; == LogPath on the direct path).
	BrainLog   string
	StderrPath string
	NoDedupe   bool
	Stop       func()
	StartedAt  int64
}

type SlowHook func(kind, label string, process BackgroundProcess) (jobID string, logPath string, stream func(chunk string), deliver func(result string, isError bool, exitCode int))

// commandExitCode preserves the process outcome separately from tool errors.
func commandExitCode(attrs []core.Attr) int {
	for _, attr := range attrs {
		if attr.Key == "exit" {
			if code, err := strconv.Atoi(attr.Value); err == nil {
				return code
			}
		}
	}
	if commandFailed(attrs) {
		return -1
	}
	return 0
}
