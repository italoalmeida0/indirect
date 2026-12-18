package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// streamRetryAttempts is the maximum number of silent retries for
// transient connect failures before the streaming request is opened.
// 2 retries (so up to 3 total attempts) covers the common case where
// the upstream provider's edge proxy briefly returns 502/503/504 or
// resets the connection before headers, without making the user wait
// noticeably long if the outage is real.
const streamRetryAttempts = 2

// emptyStreamRetryAttempts caps silent retries when an already-opened SSE
// stream ends cleanly with zero content or drops before emitting any
// meaningful user-visible delta or tool call.
const emptyStreamRetryAttempts = 2

// emptyStreamRetryBackoff computes the wait before empty/pre-content retry
// attempt n (1-based). Defined as a var so unit tests can shorten delays
// while production uses streamRetryBackoff (250ms, then 750ms).
var emptyStreamRetryBackoff = streamRetryBackoff

// maxServerRetryDelay caps how long we are willing to honor a
// server-requested Retry-After delay. When a provider asks for a
// longer wait (e.g. a quota that resets in hours), the request fails
// immediately with an informative error instead of silently blocking.
const maxServerRetryDelay = 60 * time.Second

// streamRetryBackoff returns the wait duration before retry attempt n
// (1-based). Short, fixed backoff: 250ms, then 750ms. Anything longer
// would feel like the agent froze; anything shorter starts hammering
// the provider when it's actually struggling.
func streamRetryBackoff(attempt int) time.Duration {
	switch attempt {
	case 1:
		return 250 * time.Millisecond
	default:
		return 750 * time.Millisecond
	}
}

// doStreamWithRetry performs an HTTP request that begins a streaming
// response, with up to streamRetryAttempts silent retries for transient
// connect failures. Successful responses (status 200) and non-transient
// failures (4xx, malformed bodies, etc.) are returned immediately.
//
// Retries fire on:
//   - net.Conn dial errors (connection refused, no such host, EOF
//     before headers, "upstream connect error", "connection reset")
//   - HTTP 429/500/502/503/504/524/529, except 429 responses whose
//     body indicates a terminal quota/billing limit
//
// When a retryable response carries a Retry-After (or retry-after-ms)
// header, the wait before the next attempt uses the server-requested
// delay instead of the fixed backoff, capped by maxServerRetryDelay.
//
// The handler is responsible for re-reading the request body each
// attempt; we re-create the request via newReq() because http.Request
// bodies are single-use. Callers in this package always Marshal a JSON
// body up-front, so newReq just rebuilds with bytes.NewReader on the
// captured payload.
//
// If every attempt fails, the last error/response is returned so the
// caller can format a normal error message. On context cancellation
// the loop bails out immediately with ctx.Err().
func doStreamWithRetry(ctx context.Context, client *http.Client, newReq func() (*http.Request, error)) (*http.Response, error) {
	var lastErr error
	serverDelay := time.Duration(-1) // <0: use the default fixed backoff
	for attempt := 0; attempt <= streamRetryAttempts; attempt++ {
		if attempt > 0 {
			delay := streamRetryBackoff(attempt)
			if serverDelay >= 0 {
				delay = serverDelay
			}
			serverDelay = -1
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}
		req, err := newReq()
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			if !isTransientConnectError(err) || ctx.Err() != nil {
				return nil, err
			}
			continue
		}
		if isTransientHTTPStatus(resp.StatusCode) {
			// Drain a bit of the body so we can include it in the
			// final error if every retry exhausts. We cap the read
			// at 4 KiB because edge proxies sometimes send pages.
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			trimmed := strings.TrimSpace(string(body))
			if resp.StatusCode == http.StatusTooManyRequests && isTerminalRateLimitBody(trimmed) {
				// Subscription/quota/billing limits are not transient
				// throttles; retrying only burns time. Surface the
				// response immediately so the caller formats the
				// normal "http 429: body" error.
				return synthesizeResponse(resp.StatusCode, body), nil
			}
			lastErr = &transientHTTPError{Status: resp.StatusCode, Body: trimmed}
			if attempt == streamRetryAttempts {
				// Wrap as a real *http.Response shape the caller
				// expects so it formats the error identically to a
				// non-retried failure.
				return synthesizeResponse(resp.StatusCode, body), nil
			}
			if d, ok := retryAfterDelay(resp.Header); ok {
				if d > maxServerRetryDelay {
					return nil, fmt.Errorf("server requested %s retry delay (max %s): http %d: %s",
						d.Round(time.Second), maxServerRetryDelay, resp.StatusCode, trimmed)
				}
				serverDelay = d
			}
			continue
		}
		return resp, nil
	}
	if lastErr == nil {
		lastErr = errors.New("retry loop exhausted")
	}
	return nil, lastErr
}

// transientHTTPError is the placeholder error returned while we're
// still inside the retry loop. Callers never observe it directly;
// the loop converts the final exhausted attempt into a synthesized
// http.Response so the caller's existing "http NNN: body" formatting
// keeps working unchanged.
type transientHTTPError struct {
	Status int
	Body   string
}

func (e *transientHTTPError) Error() string { return "transient http error" }

// synthesizeResponse rebuilds a closable response wrapping the captured
// body bytes so the caller's existing non-200 handling path keeps
// working without needing to know retries happened.
func synthesizeResponse(status int, body []byte) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

// isTransientConnectError reports whether err looks like a transient
// network failure that's worth retrying. The classic "upstream connect
// error or disconnect/reset before headers" from edge proxies (Envoy,
// Cloudflare, GFE) shows up as several different concrete error types
// across HTTP/1, HTTP/2, and TLS handshakes — easier to match by
// substring on the rendered message than to enumerate every type.
func isTransientConnectError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "unexpected eof") ||
		strings.Contains(msg, "eof") ||
		strings.Contains(msg, "no such host") ||
		strings.Contains(msg, "tls handshake") ||
		strings.Contains(msg, "i/o timeout") ||
		strings.Contains(msg, "transport failure") ||
		strings.Contains(msg, "upstream connect error") ||
		strings.Contains(msg, "disconnect/reset before headers")
}

// isTransientHTTPStatus reports whether a non-200 status code is
// likely transient. 429 covers rate limits and capacity throttles
// (terminal quota/billing 429s are filtered by isTerminalRateLimitBody
// in the retry loop). 500 shows up for transient backend failures on
// several providers, 524 is Cloudflare's origin timeout, and 529 is
// the overloaded status used by Anthropic-style backends.
func isTransientHTTPStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		524, // Cloudflare: a timeout occurred
		529: // overloaded
		return true
	}
	return false
}

// isTerminalRateLimitBody reports whether a 429 body describes a
// subscription, quota, or billing limit rather than a transient
// throttle. Retrying those only delays the inevitable error, and on
// some backends it can even extend the block.
func isTerminalRateLimitBody(body string) bool {
	msg := strings.ToLower(body)
	for _, needle := range []string{
		"gousagelimiterror", "freeusagelimiterror",
		"usage limit", "monthly usage limit",
		"available balance", "insufficient_quota",
		"out of budget", "quota exceeded", "billing",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// retryAfterDelay extracts a server-requested retry delay from
// response headers. "retry-after-ms" (milliseconds) wins over the
// standard "Retry-After", which may hold either delay-seconds or an
// HTTP-date. Returns false when no parseable delay is present.
func retryAfterDelay(h http.Header) (time.Duration, bool) {
	if v := h.Get("retry-after-ms"); v != "" {
		if ms, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			if ms < 0 {
				ms = 0
			}
			return time.Duration(ms * float64(time.Millisecond)), true
		}
	}
	v := h.Get("Retry-After")
	if v == "" {
		return 0, false
	}
	v = strings.TrimSpace(v)
	if secs, err := strconv.ParseFloat(v, 64); err == nil {
		if secs < 0 {
			secs = 0
		}
		return time.Duration(secs * float64(time.Second)), true
	}
	if when, err := http.ParseTime(v); err == nil {
		d := time.Until(when)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

// isRetryablePreContentStreamError reports whether an error occurring BEFORE
// any meaningful content delta or tool call was emitted to the consumer is
// safe to retry silently. Permanent client/auth/quota failures never retry.
func isRetryablePreContentStreamError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	msg := strings.ToLower(err.Error())
	if isTerminalRateLimitBody(msg) {
		return false
	}
	for _, perm := range []string{
		"invalid_request_error",
		"authentication_error",
		"permission_error",
		"not_found_error",
		"request_too_large",
		"http 400",
		"http 401",
		"http 403",
		"http 404",
	} {
		if strings.Contains(msg, perm) {
			return false
		}
	}
	if isTransientConnectError(err) {
		return true
	}
	for _, transient := range []string{
		"truncated response",
		"stream interrupted",
		"idle timeout",
		"overloaded_error",
		"api_error",
		"server_error",
		"rate_limit_error",
		"internal_error",
		"bad gateway",
		"service unavailable",
		"gateway timeout",
	} {
		if strings.Contains(msg, transient) {
			return true
		}
	}
	return false
}

// messageHasStreamContent reports whether an assembled assistant message
// carries any substantive text, reasoning, tool call, or image content.
func messageHasStreamContent(msg Message) bool {
	for _, blk := range msg.Content {
		switch v := blk.(type) {
		case TextBlock:
			if strings.TrimSpace(v.Text) != "" {
				return true
			}
		case ReasoningBlock:
			if strings.TrimSpace(v.Summary) != "" || v.Encrypted != "" {
				return true
			}
		case ToolCallBlock:
			if v.ID != "" || v.Name != "" {
				return true
			}
		case ImageBlock:
			return true
		}
	}
	return false
}

func isZeroUsage(u Usage) bool {
	return u.InputTokens == 0 &&
		u.OutputTokens == 0 &&
		u.ReasoningTokens == 0 &&
		!u.ReasoningTokensKnown &&
		u.CacheReadTokens == 0 &&
		u.CacheWriteTokens == 0 &&
		u.CostUSD == 0
}

// addRetryUsage accumulates token counters across silent pre-content retries
// without letting an all-zero failed attempt erase ReasoningTokensKnown from
// the successful attempt.
func addRetryUsage(total, next Usage) Usage {
	if isZeroUsage(total) {
		return next
	}
	if isZeroUsage(next) {
		return total
	}
	return total.Add(next)
}
