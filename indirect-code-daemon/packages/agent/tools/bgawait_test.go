package tools

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/core"
)

// pinHost fakes BgAwaitHost + BgAwaitCheckHost: one pinned task with a
// configurable status ("" = unknown id).
type pinHost struct {
	status string
	label  string
}

func (h pinHost) WaitForAnyJob(sessionID string, done <-chan struct{}) <-chan struct{} {
	return nil
}

func (h pinHost) BgTaskStatus(sessionID, jobID string) (string, string, bool) {
	if h.status == "" {
		return "", "", false
	}
	return h.status, h.label, true
}

func awaitResult(t *testing.T, tool *BgAwaitTool, args string) (core.ToolResult, time.Duration) {
	t.Helper()
	start := time.Now()
	res, err := tool.Execute(context.Background(), []byte(args), nil)
	if err != nil {
		t.Fatal(err)
	}
	return res, time.Since(start)
}

// Pinned task already terminal: bg_await returns immediately (no dead-wait,
// never fails) with a pointer to bg_check.
func TestBgAwaitReturnsImmediatelyWhenPinnedDone(t *testing.T) {
	t.Parallel()

	tool := &BgAwaitTool{Host: pinHost{status: "done", label: "bun test"}, SessionID: "s"}
	res, elapsed := awaitResult(t, tool, `{"max_wait_seconds":300,"waiting_for":"bg_1","summary":"Waiting for build"}`)
	if elapsed > 10*time.Second {
		t.Fatalf("pinned-done 300s await must return immediately, took %s", elapsed)
	}
	info := envAttr(res, "info")
	if !strings.Contains(info, "bg_1") || !strings.Contains(info, "bg_check") {
		t.Fatalf("info must name the task + bg_check: %q", info)
	}
	if got := envAttr(res, "summary"); got != "Waiting for build" {
		t.Fatalf("summary attr = %q, want %q", got, "Waiting for build")
	}
}

// Cross-harness description fallback remains accepted; retired legacy reason key is rejected.
func TestBgAwaitAcceptsDescriptionFallbackAndRejectsLegacyReason(t *testing.T) {
	t.Parallel()

	tool := &BgAwaitTool{Host: pinHost{status: "done", label: "bun test"}, SessionID: "s"}
	res, _ := awaitResult(t, tool, `{"max_wait_seconds":60,"waiting_for":"bg_1","description":"Waiting for test suite"}`)
	if got := envAttr(res, "summary"); got != "Waiting for test suite" {
		t.Fatalf("summary attr from description fallback = %q", got)
	}
	if _, err := tool.Execute(context.Background(), []byte(`{"max_wait_seconds":60,"waiting_for":"bg_1","reason":"legacy wait reason"}`), nil); err == nil {
		t.Fatal("legacy reason key must be rejected")
	}
}

// Unknown pinned id: warn, never fail.
func TestBgAwaitWarnsOnUnknownPinnedID(t *testing.T) {
	t.Parallel()

	tool := &BgAwaitTool{Host: pinHost{}, SessionID: "s"}
	res, _ := awaitResult(t, tool, `{"max_wait_seconds":5,"waiting_for":"bg_nope","summary":"Waiting for task"}`)
	if !strings.Contains(envAttr(res, "info"), "unknown") {
		t.Fatalf("unknown id must warn: %q", envAttr(res, "info"))
	}
	if got := envAttr(res, "status"); got != "unknown_task" {
		t.Fatalf("status attr = %q", got)
	}
}

// waiting_for/summary are required; summary trims and caps at 100.
func TestBgAwaitRequiresWaitingForAndReason(t *testing.T) {
	t.Parallel()

	tool := &BgAwaitTool{Host: pinHost{status: "running", label: "x"}, SessionID: "s"}
	for _, args := range []string{
		`{"max_wait_seconds":5,"summary":"Waiting for build"}`,
		`{"max_wait_seconds":5,"waiting_for":"bg_1"}`,
		`{"max_wait_seconds":5,"waiting_for":"bg_1","summary":"   "}`,
		`{"waiting_for":"bg_1","summary":"Waiting for build"}`,
	} {
		if _, err := tool.Execute(context.Background(), []byte(args), nil); err == nil {
			t.Fatalf("args %s must fail", args)
		}
	}
}

// Running pinned task: a short await runs its course with the summary up front.
func TestBgAwaitRunsFullWhenPinnedRunning(t *testing.T) {
	t.Parallel()

	tool := &BgAwaitTool{Host: pinHost{status: "running", label: "bun test"}, SessionID: "s"}
	res, elapsed := awaitResult(t, tool, `{"max_wait_seconds":1,"waiting_for":"bg_1","summary":"Waiting for build"}`)
	if elapsed < time.Second {
		t.Fatalf("bg_await must run its full second, took %s", elapsed)
	}
	if envAttr(res, "summary") != "Waiting for build" || envAttr(res, "status") != "timeout" {
		t.Fatalf("expected summary + timeout status, got %q / %q", envAttr(res, "summary"), envAttr(res, "status"))
	}
	if envAttr(res, "waited") != "1s" {
		t.Fatalf("waited attr = %q", envAttr(res, "waited"))
	}
}

// orderedHost simulates the race window: the pinned job finishes inside
// BgTaskStatus. The subscription must already exist at that point.
type orderedHost struct {
	mu    sync.Mutex
	calls []string
	wake  chan struct{}
}

func (h *orderedHost) WaitForAnyJob(string, <-chan struct{}) <-chan struct{} {
	h.mu.Lock()
	h.calls = append(h.calls, "wait")
	wake := h.wake
	h.mu.Unlock()
	return wake
}

func (h *orderedHost) BgTaskStatus(string, string) (string, string, bool) {
	h.mu.Lock()
	h.calls = append(h.calls, "status")
	wake := h.wake
	h.mu.Unlock()
	// The job finishes in the window between the status read and what the
	// old code did next (subscribe).
	select {
	case <-wake:
	default:
		close(wake)
	}
	return "running", "job", true
}

func TestBgAwaitSubscribesBeforeStatusCheck(t *testing.T) {
	t.Parallel()

	host := &orderedHost{wake: make(chan struct{})}
	tool := &BgAwaitTool{Host: host, SessionID: "s"}
	res, elapsed := awaitResult(t, tool, `{"max_wait_seconds":5,"waiting_for":"bg_1","summary":"waiting for build"}`)
	if elapsed > 2*time.Second {
		t.Fatalf("bg_await dead-waited after the job finished: %s", elapsed)
	}
	if envAttr(res, "status") != "woken_early" {
		t.Fatalf("status = %q, want woken_early", envAttr(res, "status"))
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	if strings.Join(host.calls, ",") != "wait,status" {
		t.Fatalf("host calls = %v, want subscription before the status check", host.calls)
	}
}
