package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

// BgAwaitMaxWaitSeconds caps a single bg_await call at 270s (4m30s) so the
// conversation stays safely under the 5-minute KV-cache TTL while waiting on
// long-running background jobs.
const BgAwaitMaxWaitSeconds = 270

// BgAwaitArgs are the model-facing arguments of the bg_await tool.
type BgAwaitArgs struct {
	// Seconds to wait (1–270; larger values are capped at 270s). The wait ends
	// early — with an inline diagnostic preview — when the background task finishes.
	MaxWaitSeconds float64 `json:"max_wait_seconds"`
	// WaitingFor is the bg task id (the job_id from the detached
	// command's placeholder) this sleep waits on. Required:
	// it pins the wait to a task that is still running, so a stale
	// sleep (task already finished) returns immediately instead of
	// dead-waiting or failing.
	WaitingFor string `json:"waiting_for"`
	// Summary is a ≤100-char note shown in the row body (what is being
	// waited on). Required, non-empty after trim; longer text is cut.
	Summary string `json:"summary"`
	// Reason is the legacy alias for Summary (accepted for backward compatibility).
	Reason string `json:"reason,omitempty"`
	// Description is accepted as a fallback alias for Summary when callers pass
	// `description` instead of `summary`.
	Description string `json:"description,omitempty"`
}

// BgAwaitHost lets the bg_await tool observe background jobs: while it waits,
// any of the session's jobs finishing wakes it immediately.
type BgAwaitHost interface {
	// WaitForAnyJob reports (via channel close) when any job owned by
	// sessionID leaves the running state. The channel is closed at most
	// once; nil = no background support (the await runs its full duration).
	WaitForAnyJob(sessionID string, done <-chan struct{}) <-chan struct{}
}

// BgAwaitCheckHost is an optional BgAwaitHost extension: it reports the
// state of ONE task, so bg_await(waiting_for=id) can return immediately when
// the pinned task already left the running state.
type BgAwaitCheckHost interface {
	// BgTaskStatus returns the task status ("running", "done", "error",
	// "cancelled") and label. ok=false when the id is unknown or foreign.
	BgTaskStatus(sessionID, jobID string) (status, label string, ok bool)
}

// BgAwaitTool parks the model for a bounded wait — the "wait for the
// background task" primitive. It ends early when a background task of the
// session finishes (returning a concise diagnostic preview inline when available),
// so the model does not need to poll or spend an extra bg_check round-trip.
type BgAwaitTool struct {
	Host      BgAwaitHost
	SessionID string
}

func (*BgAwaitTool) Name() string { return "bg_await" }

func (*BgAwaitTool) Description() string {
	return `Wait for a background task to finish (or for max_wait_seconds to pass, capped at 270s to keep prompt cache warm). REQUIRED args: waiting_for (the bg task id from the detach placeholder) and summary (≤100 chars describing what you are waiting for, shown in the UI). The wait ends EARLY — with an inline diagnostic preview of the finished output — as soon as your background task finishes. If the pinned task already finished, bg_await returns immediately with its diagnostic summary (no dead-wait, never fails). Prefer a generous max_wait_seconds up to 270: bg_await(270, ...) returns immediately when the task completes after 5s. Use this instead of a terminal sleep command: a shell sleep would itself detach into another background task.`
}

func (*BgAwaitTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"max_wait_seconds":{"type":"number","minimum":1,"maximum":270,"description":"Upper bound of the wait in seconds (1–270; larger values are capped at 270s to stay under KV-cache TTL). Ends early when a background task finishes."},"waiting_for":{"type":"string","description":"Background task id — the exact job_id from the detached command's placeholder. Required."},"summary":{"type":"string","description":"Brief 2-5 word noun phrase describing what you are waiting for (max 100 chars, shown in the UI). Capitalize like a sentence. Some examples: 'Unit test completion', 'Package build finish', 'Dev server startup'. Required.","maxLength":100}},"required":["max_wait_seconds","waiting_for","summary"]}`)
}

func (*BgAwaitTool) ToolConcurrencyClass(json.RawMessage) string { return "exclusive" }

func (t *BgAwaitTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	var a BgAwaitArgs
	if err := unmarshalArgs(raw, &a); err != nil {
		return core.ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	if a.MaxWaitSeconds < 1 || math.IsNaN(a.MaxWaitSeconds) || math.IsInf(a.MaxWaitSeconds, 0) {
		return core.ToolResult{}, fmt.Errorf("max_wait_seconds must be between 1 and %d", BgAwaitMaxWaitSeconds)
	}
	effectiveWaitSec := a.MaxWaitSeconds
	capped := false
	if effectiveWaitSec > BgAwaitMaxWaitSeconds {
		effectiveWaitSec = BgAwaitMaxWaitSeconds
		capped = true
	}
	jobID := strings.TrimSpace(a.WaitingFor)
	if jobID == "" {
		return core.ToolResult{}, fmt.Errorf("waiting_for is required: pass the background task id (the job_id from the detached command's placeholder) this await waits on")
	}
	summary := normalizeTaskSummary(a.Summary)
	if summary == "" {
		summary = normalizeTaskSummary(a.Reason)
	}
	if summary == "" {
		summary = normalizeTaskSummary(a.Description)
	}
	if summary == "" {
		return core.ToolResult{}, fmt.Errorf("summary is required: describe in ≤100 chars what you are waiting for")
	}
	wait := time.Duration(effectiveWaitSec * float64(time.Second))
	// Subscribe BEFORE the initial status check: a job that finishes in
	// the window between BgTaskStatus and the subscription would otherwise
	// never close wake and bg_await would dead-wait for the full duration.
	var wake <-chan struct{}
	if t.Host != nil {
		// Child channel so the registry watcher exits when the wait itself
		// ends (timer, cancel or early wake): otherwise every bg_await call
		// leaks one polling goroutine until the turn ends.
		done := make(chan struct{})
		defer close(done)
		wake = t.Host.WaitForAnyJob(t.SessionID, done)
	}
	// Pinned-task shortcut: the wait is justified by a task that is still
	// running. Unknown/foreign ids warn (never fail); an already-terminal
	// task returns immediately with an inline diagnostic preview when available.
	if t.Host != nil {
		if ch, ok := t.Host.(BgAwaitCheckHost); ok {
			status, label, found := ch.BgTaskStatus(t.SessionID, jobID)
			if !found {
				return core.ToolResult{Attrs: []core.Attr{
					{Key: "summary", Value: summary},
					{Key: "status", Value: "unknown_task"},
					{Key: "job_id", Value: jobID},
					{Key: "info", Value: fmt.Sprintf("background task %s is unknown in this session — nothing to wait for. Use bg_check with a valid id.", jobID)},
				}}, nil
			}
			if status != "running" {
				res := core.ToolResult{Attrs: []core.Attr{
					{Key: "summary", Value: summary},
					{Key: "status", Value: "already_" + status},
					{Key: "job_id", Value: jobID},
					{Key: "command", Value: label},
					{Key: "info", Value: fmt.Sprintf("background task %s (%s) already %s — its completion notice is in context above. Use bg_check with job_id %s to read the output.", jobID, label, status, jobID)},
				}}
				t.attachInlineJobPreview(&res, jobID)
				return res, nil
			}
		}
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	// No ticking progress: the row body stays empty while waiting and the
	// header shows a live remaining counter instead (computed client-side
	// from the tool start). Progress events append forever, so a per-second
	// tick would pile "29s left28s left…" into the transcript.
	_ = progress

	start := time.Now()
	select {
	case <-ctx.Done():
		return core.ToolResult{Attrs: []core.Attr{
			{Key: "summary", Value: summary},
			{Key: "status", Value: "cancelled"},
			{Key: "job_id", Value: jobID},
		}}, nil
	case <-timer.C:
		attrs := []core.Attr{
			{Key: "summary", Value: summary},
			{Key: "status", Value: "timeout"},
			{Key: "job_id", Value: jobID},
			{Key: "waited", Value: humanizeSeconds(effectiveWaitSec)},
		}
		if capped {
			attrs = append(attrs, core.Attr{Key: "capped_max_wait", Value: strconv.Itoa(BgAwaitMaxWaitSeconds)})
		}
		attrs = append(attrs, core.Attr{Key: "info", Value: fmt.Sprintf("background task %s is still running after %s — its completion notice has not arrived yet. Read what it produced so far with bg_check, or call bg_await again.", jobID, humanizeSeconds(effectiveWaitSec))})
		return core.ToolResult{Attrs: attrs}, nil
	case <-wake:
		res := core.ToolResult{Attrs: []core.Attr{
			{Key: "summary", Value: summary},
			{Key: "status", Value: "woken_early"},
			{Key: "job_id", Value: jobID},
			{Key: "waited", Value: humanizeSeconds(time.Since(start).Seconds())},
			{Key: "info", Value: "a background task finished — its completion notice is now in context."},
		}}
		t.attachInlineJobPreview(&res, jobID)
		return res, nil
	}
}

// attachInlineJobPreview reads the finished pinned job's log (when Host also
// implements BgCheckHost) and attaches a concise arrival_spill-style diagnostic
// preview directly in ToolResult.Content, eliminating an extra bg_check + read turn.
func (t *BgAwaitTool) attachInlineJobPreview(res *core.ToolResult, jobID string) {
	if t == nil || t.Host == nil || res == nil {
		return
	}
	bh, ok := t.Host.(BgCheckHost)
	if !ok {
		return
	}
	tailRes, err := bh.ReadBackgroundTask(t.SessionID, jobID, 0, 500)
	if err != nil || !tailRes.Found || tailRes.Status == "running" {
		return
	}

	res.Attrs = append(res.Attrs,
		core.Attr{Key: "job_status", Value: tailRes.Status},
		core.Attr{Key: "exit", Value: strconv.Itoa(tailRes.ExitCode)},
	)
	if tailRes.Total > 0 {
		res.Attrs = append(res.Attrs, core.Attr{Key: "lines", Value: strconv.FormatInt(tailRes.Total, 10)})
	}

	if tailRes.Total == 0 || strings.TrimSpace(tailRes.Text) == "" {
		return
	}

	fullText := tailRes.Text
	footer := fmt.Sprintf("[job %s %s (exit %d, %d lines) — call bg_check(job_id=%q) if you need additional lines]",
		jobID, tailRes.Status, tailRes.ExitCode, tailRes.Total, jobID)

	// If the log was larger than the 500-line tail window, prepend the first 35
	// lines so BuildDiagnosticPreview shows head + diagnostics + tail cleanly.
	if tailRes.From > 1 {
		if headRes, herr := bh.ReadBackgroundTask(t.SessionID, jobID, 1, arrivalSpillHeadLines); herr == nil && headRes.Found && headRes.Text != "" {
			omitted := tailRes.From - headRes.To - 1
			if omitted > 0 {
				fullText = headRes.Text + fmt.Sprintf("\n--- [%d earlier lines omitted (L%d-L%d)] ---\n", omitted, headRes.To+1, tailRes.From-1) + tailRes.Text
			} else {
				fullText = headRes.Text + "\n" + tailRes.Text
			}
		}
	}

	preview := BuildDiagnosticPreview(fullText, footer)
	if preview != "" {
		res.Content = []provider.Content{provider.TextBlock{Text: preview}}
	}
}

// humanizeSeconds renders a duration in the "Xh Ym Zs" style. Zero parts
// are omitted ("7s", "50m 10s", "2h 20m 2s").
func formatHMS(total int) string {
	if total < 60 {
		return fmt.Sprintf("%ds", total)
	}
	h := total / 3600
	m := (total % 3600) / 60
	sec := total % 60
	if h > 0 {
		parts := fmt.Sprintf("%dh", h)
		if m > 0 {
			parts += fmt.Sprintf(" %dm", m)
		}
		if sec > 0 {
			parts += fmt.Sprintf(" %ds", sec)
		}
		return parts
	}
	if sec > 0 {
		return fmt.Sprintf("%dm %ds", m, sec)
	}
	return fmt.Sprintf("%dm", m)
}

func humanizeSeconds(s float64) string {
	return formatHMS(int(s))
}
