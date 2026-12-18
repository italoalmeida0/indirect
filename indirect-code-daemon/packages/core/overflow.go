package core

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var contextOverflowPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)prompt is too long`),
	regexp.MustCompile(`(?i)request_too_large`),
	regexp.MustCompile(`(?i)input is too long for requested model`),
	regexp.MustCompile(`(?i)exceeds the context window`),
	regexp.MustCompile(`(?i)exceeds (?:the )?(?:model'?s )?maximum context length`),
	regexp.MustCompile(`(?i)input token count.*exceeds the maximum`),
	regexp.MustCompile(`(?i)tokens in request more than max tokens allowed`),
	regexp.MustCompile(`(?i)maximum prompt length is \d+`),
	regexp.MustCompile(`(?i)reduce the length of (?:either one|the messages)`),
	regexp.MustCompile(`(?i)maximum context length is \d+ tokens`),
	regexp.MustCompile(`(?i)exceeds (?:the )?maximum allowed input length`),
	regexp.MustCompile(`(?i)input \(\d+ tokens\) is longer than the model'?s context length`),
	regexp.MustCompile(`(?i)exceeds the available context size`),
	regexp.MustCompile(`(?i)greater than the context length`),
	regexp.MustCompile(`(?i)context window exceeds limit`),
	regexp.MustCompile(`(?i)exceeded model token limit`),
	regexp.MustCompile(`(?i)context[_ ]length[_ ]exceeded`),
	regexp.MustCompile(`(?i)request entity too large`),
	regexp.MustCompile(`(?i)payload too large`),
	regexp.MustCompile(`(?i)\bhttp 413\b`),
	regexp.MustCompile(`(?i)\bstatus code 413\b`),
	regexp.MustCompile(`(?i)body exceeded`),
	regexp.MustCompile(`(?i)context length is only \d+ tokens`),
	regexp.MustCompile(`(?i)input length.*exceeds.*context length`),
	regexp.MustCompile(`(?i)prompt too long; exceeded (?:max )?context length`),
	regexp.MustCompile(`(?i)too large for model with \d+ maximum context length`),
	regexp.MustCompile(`(?i)prompt has [\d,]+ tokens?, but the configured context size is`),
	regexp.MustCompile(`(?i)model_context_window_exceeded`),
	regexp.MustCompile(`(?i)too many tokens`),
	regexp.MustCompile(`(?i)token limit exceeded`),
	regexp.MustCompile(`(?i)range of input length should be \[\d+,\s*\d+\]`),
	regexp.MustCompile(`(?i)max_model_len`),
	regexp.MustCompile(`(?i)max_seq_len`),
	regexp.MustCompile(`(?i)max_input_tokens`),
	regexp.MustCompile(`(?i)max_prompt_tokens`),
	regexp.MustCompile(`(?i)(?:input|prompt|request|messages?|total)[_ ]tokens?[^\n]{0,40}(?:exceed|greater than|more than|over|[\s\d)]>=?\s*\d)`),
	regexp.MustCompile(`(?i)\b\d[\d,]*\s+tokens?\s*>=?\s*\d[\d,]*`),
	regexp.MustCompile(`(?i)reduce (?:your )?(?:prompt|input|messages|context)`),
}

var upstreamContextLimitPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)prompt is too long:\s*[\d,]+\s*tokens?\s*>\s*(\d[\d,]*)`),
	regexp.MustCompile(`(?i)maximum context length is (\d[\d,]*)`),
	regexp.MustCompile(`(?i)context window of (\d[\d,]*)`),
	regexp.MustCompile(`(?i)exceeds[^\n\d]{0,25}context length \(?(\d[\d,]*)\)?`),
	regexp.MustCompile(`(?i)context length is (?:only )?(\d[\d,]*)`),
	regexp.MustCompile(`(?i)range of input length should be \[\d+,\s*(\d[\d,]*)\]`),
	regexp.MustCompile(`(?i)max_model_len[\s:=(\[]+(\d[\d,]*)`),
	regexp.MustCompile(`(?i)max_seq_len[\s:=(\[]+(\d[\d,]*)`),
	regexp.MustCompile(`(?i)max_input_tokens[\s:=(\[]+(\d[\d,]*)`),
	regexp.MustCompile(`(?i)max_prompt_tokens[\s:=(\[]+(\d[\d,]*)`),
	regexp.MustCompile(`(?i)with (\d[\d,]*) maximum context length`),
	regexp.MustCompile(`(?i)configured context size is (\d[\d,]*)`),
	regexp.MustCompile(`(?i)maximum prompt length is (\d[\d,]*)`),
	regexp.MustCompile(`(?i)(?:input|prompt|request|messages?|total)[_ ]tokens?(?:[:\s=]+(?:\([\d,]+\)|[\d,]+))?\s+>=?\s*(\d[\d,]*)`),
	regexp.MustCompile(`(?i)(?:input|prompt|request|messages?|total)[_ ]tokens?[:\s=]*(?:\([\d,]+\)|[\d,]+)\s*>=?\s*(\d[\d,]*)`),
	regexp.MustCompile(`(?i)\b[\d,]+\s+tokens?\s*>\s*(\d[\d,]*)`),
}

var (
	exceedsLimitOfPattern       = regexp.MustCompile(`(?i)exceeds(?: the)? limit of (\d[\d,]*)`)
	nonTokenLimitUnitPattern    = regexp.MustCompile(`(?i)\b(?:bytes?|octets?|kb|kib|mb|mib|gb|gib|tb|kilobytes?|megabytes?|gigabytes?|pixels?|px|mp|megapixels?|dimensions?|resolution|width|height|images?|photos?|frames?|files?|attachments?|body|payload|file[_ ]size|image[_ ]size|payload[_ ]size|requests?|rpm|tpm|qps|seconds?|ms|milliseconds?)\b`)
	trailingNonTokenUnitPattern = regexp.MustCompile(`(?i)^\s*(?:bytes?|octets?|kb|kib|mb|mib|gb|gib|tb|kilobytes?|megabytes?|gigabytes?|pixels?|px|mp|megapixels?|images?|photos?|frames?|files?|requests?|seconds?|ms)\b`)
	tokenLimitContextPattern    = regexp.MustCompile(`(?i)\b(?:tokens?|context|prompt|input[_ ]length|seq(?:uence)?[_ ]length|window|messages?)\b`)
)

// parseGuardedExceedsLimit parses "exceeds [the] limit of N" ONLY when the
// surrounding text refers to a token/context limit and NOT a byte, KB/MB/GB,
// pixel/dimension, image-count, or request-rate limit.
func parseGuardedExceedsLimit(msg string) (int, bool) {
	locs := exceedsLimitOfPattern.FindAllStringSubmatchIndex(msg, -1)
	best := 0
	matched := false
	for _, loc := range locs {
		if len(loc) < 4 {
			continue
		}
		matchStart, matchEnd := loc[0], loc[1]
		numStart, numEnd := loc[2], loc[3]
		before := msg[max(0, matchStart-64):matchStart]
		after := msg[matchEnd:min(len(msg), matchEnd+32)]
		if nonTokenLimitUnitPattern.MatchString(before) || nonTokenLimitUnitPattern.MatchString(after) {
			continue
		}
		if !tokenLimitContextPattern.MatchString(before) && !tokenLimitContextPattern.MatchString(after) && !tokenLimitContextPattern.MatchString(msg) {
			continue
		}
		matched = true
		raw := strings.ReplaceAll(msg[numStart:numEnd], ",", "")
		if n, convErr := strconv.Atoi(raw); convErr == nil && n >= 2048 {
			if best == 0 || n < best {
				best = n
			}
		}
	}
	return best, matched
}

// ParseUpstreamContextLimit extracts the real token ceiling (>= 2048) reported
// by an upstream context-overflow error message, or 0 when none can be parsed.
// Used when a gateway model alias advertises a larger ContextWindow than the
// concrete upstream target (e.g. 524k alias backed by a 128k DeepSeek target).
func ParseUpstreamContextLimit(err error) int {
	if err == nil {
		return 0
	}
	msg := strings.TrimSpace(unicodeJSONUnescaper.Replace(err.Error()))
	if msg == "" {
		return 0
	}
	for _, excl := range contextOverflowExclusions {
		if excl.MatchString(msg) {
			return 0
		}
	}
	if vErr := ClassifyVisionOrPayloadError(err); vErr != nil && (vErr.Kind == KindVisionUnsupported || vErr.Kind == KindImageCountCap) {
		return 0
	}
	best := 0
	consider := func(n int) {
		if n >= 2048 && (best == 0 || n < best) {
			best = n
		}
	}
	for _, p := range upstreamContextLimitPatterns {
		if loc := p.FindStringSubmatchIndex(msg); len(loc) >= 4 {
			after := msg[loc[3]:min(len(msg), loc[3]+24)]
			if trailingNonTokenUnitPattern.MatchString(after) {
				continue
			}
			raw := strings.ReplaceAll(msg[loc[2]:loc[3]], ",", "")
			if n, convErr := strconv.Atoi(raw); convErr == nil {
				consider(n)
			}
		}
	}
	if n, ok := parseGuardedExceedsLimit(msg); ok {
		consider(n)
	}
	return best
}

var contextOverflowExclusions = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^(throttling error|service unavailable):`),
	regexp.MustCompile(`(?i)rate limit`),
	regexp.MustCompile(`(?i)too many requests`),
	regexp.MustCompile(`(?i)\bhttp 429\b`),
	regexp.MustCompile(`(?i)\bstatus code 429\b`),
}

// VisionErrorKind classifies upstream multimodal / payload rejection errors
// so runLoop can shed or dehydrate wire images reactively in-turn.
type VisionErrorKind int

const (
	KindNone VisionErrorKind = iota
	KindImageCountCap
	KindVisionUnsupported
	KindImagePayloadTooLarge
)

// VisionPayloadError describes a parsed multimodal or payload-size rejection.
type VisionPayloadError struct {
	Kind       VisionErrorKind
	MaxAllowed int
	HasMax     bool
}

var visionUnsupportedPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)does not support image`),
	regexp.MustCompile(`(?i)doesn'?t support image`),
	regexp.MustCompile(`(?i)image input is not supported`),
	regexp.MustCompile(`(?i)images? are not supported`),
	regexp.MustCompile(`(?i)vision is not supported`),
	regexp.MustCompile(`(?i)does not support vision`),
	regexp.MustCompile(`(?i)multimodal[^\n]{0,60}not supported`),
	regexp.MustCompile(`(?i)no endpoints found that support image`),
	regexp.MustCompile(`(?i)unsupported content (?:block )?type[^\n]{0,60}image`),
	regexp.MustCompile(`(?i)unknown variant[^\n]{0,60}image`),
	regexp.MustCompile(`(?i)image_url is not supported`),
	regexp.MustCompile(`(?i)modality[^\n]{0,40}image[^\n]{0,40}not supported`),
}

var imageCountCapWithLimitPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)too many images[^\d\n]{0,30}\d+\s*>\s*(\d+)`),
	regexp.MustCompile(`(?i)at most (\d+) images?`),
	regexp.MustCompile(`(?i)maximum (?:number of )?images?[^\d\n]{0,35}(\d+)`),
	regexp.MustCompile(`(?i)max(?:imum)? of (\d+) images?`),
	regexp.MustCompile(`(?i)more than (\d+) images?`),
	regexp.MustCompile(`(?i)up to (\d+) images?`),
	regexp.MustCompile(`(?i)exceeds? (?:the )?(?:maximum|limit) of (\d+) images?`),
	regexp.MustCompile(`(?i)limit[-_ ]mm[-_ ]per[-_ ]prompt[^\d\n]{0,35}(\d+)`),
}

var imageCountCapGenericPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)too many images`),
	regexp.MustCompile(`(?i)limit[-_ ]mm[-_ ]per[-_ ]prompt`),
	regexp.MustCompile(`(?i)image count exceeds`),
}

var imagePayloadTooLargePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)exceeds? max(?:imum)? allowed size for many-image`),
	regexp.MustCompile(`(?i)image exceeds\b`),
	regexp.MustCompile(`(?i)image dimensions? exceed`),
	regexp.MustCompile(`(?i)image[^\n]{0,40}too large`),
	regexp.MustCompile(`(?i)max_pixels`),
	regexp.MustCompile(`(?i)base64[^\n]{0,40}too large`),
	regexp.MustCompile(`(?i)\bhttp 413\b`),
	regexp.MustCompile(`(?i)\bstatus code 413\b`),
	regexp.MustCompile(`(?i)payload too large`),
	regexp.MustCompile(`(?i)request entity too large`),
	regexp.MustCompile(`(?i)body exceeded`),
}

var unicodeJSONUnescaper = strings.NewReplacer(
	`\u003e`, `>`,
	`\u003E`, `>`,
	`\u003c`, `<`,
	`\u003C`, `<`,
	`\u0026`, `&`,
)

// ClassifyVisionOrPayloadError parses real upstream multimodal and payload-cliff
// errors across Anthropic, OpenAI, OpenRouter, Gemini, vLLM, SGLang, Qwen, and DeepSeek.
func ClassifyVisionOrPayloadError(err error) *VisionPayloadError {
	if err == nil {
		return nil
	}
	msg := strings.TrimSpace(unicodeJSONUnescaper.Replace(err.Error()))
	if msg == "" {
		return nil
	}
	for _, excl := range contextOverflowExclusions {
		if excl.MatchString(msg) {
			return nil
		}
	}

	for _, p := range visionUnsupportedPatterns {
		if p.MatchString(msg) {
			return &VisionPayloadError{
				Kind:       KindVisionUnsupported,
				MaxAllowed: 0,
				HasMax:     true,
			}
		}
	}

	for _, p := range imageCountCapWithLimitPatterns {
		if m := p.FindStringSubmatch(msg); len(m) >= 2 {
			if n, convErr := strconv.Atoi(m[1]); convErr == nil && n >= 0 {
				return &VisionPayloadError{
					Kind:       KindImageCountCap,
					MaxAllowed: n,
					HasMax:     true,
				}
			}
		}
	}
	for _, p := range imageCountCapGenericPatterns {
		if p.MatchString(msg) {
			return &VisionPayloadError{
				Kind:   KindImageCountCap,
				HasMax: false,
			}
		}
	}

	for _, p := range imagePayloadTooLargePatterns {
		if p.MatchString(msg) {
			return &VisionPayloadError{
				Kind: KindImagePayloadTooLarge,
			}
		}
	}
	return nil
}

// IsContextOverflow reports whether an error from an LLM provider indicates
// that the context window length or prompt size was exceeded.
func IsContextOverflow(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.TrimSpace(unicodeJSONUnescaper.Replace(err.Error()))
	if msg == "" {
		return false
	}
	for _, excl := range contextOverflowExclusions {
		if excl.MatchString(msg) {
			return false
		}
	}
	// Image-specific count or vision-modality rejections are handled by
	// ClassifyVisionOrPayloadError, not generic text overflow compaction.
	if vErr := ClassifyVisionOrPayloadError(err); vErr != nil && (vErr.Kind == KindVisionUnsupported || vErr.Kind == KindImageCountCap) {
		return false
	}
	for _, p := range contextOverflowPatterns {
		if p.MatchString(msg) {
			return true
		}
	}
	if _, ok := parseGuardedExceedsLimit(msg); ok {
		return true
	}
	return false
}

// Non-retryable upstream error patterns: client-caused rejections where
// retrying the identical request can never succeed (400-class, 413, auth).
// Rate limits (429) and 5xx are deliberately absent: those are transient
// and keep the turn alive on the backoff schedule. Context-overflow and
// multimodal rejections are handled in dedicated finite recovery passes
// before canRetryError is consulted, and must NEVER enter infinite backoff.
var nonRetryablePatterns = []*regexp.Regexp{
	regexp.MustCompile(`\bhttp 400\b`),
	regexp.MustCompile(`\bhttp 401\b`),
	regexp.MustCompile(`\bhttp 403\b`),
	regexp.MustCompile(`\bhttp 413\b`),
	regexp.MustCompile(`\bstatus code 400\b`),
	regexp.MustCompile(`\bstatus code 401\b`),
	regexp.MustCompile(`\bstatus code 403\b`),
	regexp.MustCompile(`\bstatus code 413\b`),
	regexp.MustCompile(`(?i)invalid_request_error`),
	regexp.MustCompile(`(?i)authentication_error`),
	regexp.MustCompile(`(?i)invalid_api_key`),
	regexp.MustCompile(`(?i)incorrect api key`),
	regexp.MustCompile(`(?i)payload too large`),
	regexp.MustCompile(`(?i)request entity too large`),
	regexp.MustCompile(`(?i)body exceeded`),
	regexp.MustCompile(`(?i)unsupported (parameter|value)`),
	regexp.MustCompile(`(?i)not supported for .* in /v1/`),
	regexp.MustCompile(`(?i)unrecognized request argument`),
	regexp.MustCompile(`(?i)unknown (parameter|field)`),
	regexp.MustCompile(`(?i)invalid (parameter|value|request)`),
	regexp.MustCompile(`(?i)unsupported protocol scheme`),
	regexp.MustCompile(`(?i)unsupported scheme`),
}

// QuotaErrorKind distinguishes hard billing/quota exhaustion from transient
// rate-limit / capacity rejections.
type QuotaErrorKind int

const (
	QuotaKindNone QuotaErrorKind = iota
	// QuotaKindTerminalQuota indicates non-transient quota/billing exhaustion
	// (e.g. insufficient_quota, billing limit, HTTP 402, budget exceeded) that
	// must not spin in exponential backoff.
	QuotaKindTerminalQuota
	// QuotaKindCapacityRateLimit indicates a transient 429 / overloaded /
	// capacity rejection that may retry up to Agent.MaxRateLimitRetries when set.
	QuotaKindCapacityRateLimit
)

// QuotaOrCapacityError wraps a provider quota, billing, or capacity/rate-limit
// error so callers (e.g. subagents and swarm workers) can detect it via
// errors.As and surface or park cleanly instead of spinning in backoff.
type QuotaOrCapacityError struct {
	Kind QuotaErrorKind
	Err  error
}

func (e *QuotaOrCapacityError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	if e.Kind == QuotaKindTerminalQuota {
		return "quota or billing limit exhausted"
	}
	return "rate limit or capacity exceeded"
}

func (e *QuotaOrCapacityError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IsTerminalQuota reports whether this error represents hard quota/billing
// exhaustion that should not be retried verbatim.
func (e *QuotaOrCapacityError) IsTerminalQuota() bool {
	return e != nil && e.Kind == QuotaKindTerminalQuota
}

var terminalQuotaPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)insufficient_quota`),
	regexp.MustCompile(`(?i)exceeded your current quota`),
	regexp.MustCompile(`(?i)billing_hard_limit`),
	regexp.MustCompile(`(?i)billing limit`),
	regexp.MustCompile(`(?i)credit balance is too low`),
	regexp.MustCompile(`(?i)insufficient credits`),
	regexp.MustCompile(`(?i)out of credits`),
	regexp.MustCompile(`(?i)payment required`),
	regexp.MustCompile(`(?i)\bhttp 402\b`),
	regexp.MustCompile(`(?i)\bstatus code 402\b`),
	regexp.MustCompile(`(?i)account_budget_exceeded`),
	regexp.MustCompile(`(?i)key_budget_exceeded`),
	regexp.MustCompile(`(?i)plan_limit_exceeded`),
	regexp.MustCompile(`(?i)budget[_ ]exceeded`),
	regexp.MustCompile(`(?i)allowance[_ ]exceeded`),
	regexp.MustCompile(`(?i)quota_exhausted`),
}

var genericQuotaExceededPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bquota[_ ]exceeded\b`),
	regexp.MustCompile(`(?i)you have exceeded your quota`),
}

var transientRetryHintPattern = regexp.MustCompile(`(?i)(try again|retry after|per minute|per second|\brpm\b|\btpm\b|rate[_ ]limit)`)

var capacityRateLimitPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bhttp 429\b`),
	regexp.MustCompile(`(?i)\bstatus code 429\b`),
	regexp.MustCompile(`(?i)rate_limit_error`),
	regexp.MustCompile(`(?i)rate[_ ]limit`),
	regexp.MustCompile(`(?i)too many requests`),
	regexp.MustCompile(`(?i)overloaded_error`),
	regexp.MustCompile(`(?i)\boverloaded\b`),
	regexp.MustCompile(`(?i)\bhttp 529\b`),
	regexp.MustCompile(`(?i)\bstatus code 529\b`),
	regexp.MustCompile(`(?i)resource_exhausted`),
	regexp.MustCompile(`(?i)usage limit`),
	regexp.MustCompile(`(?i)quota[_ ]exceeded`),
	regexp.MustCompile(`(?i)at capacity`),
	regexp.MustCompile(`(?i)servers are busy`),
}

// ClassifyQuotaOrCapacityError inspects an upstream provider error and returns
// a structured *QuotaOrCapacityError if it reflects quota/billing exhaustion or
// a rate-limit/capacity rejection. Returns nil for unrelated errors.
func ClassifyQuotaOrCapacityError(err error) *QuotaOrCapacityError {
	if err == nil {
		return nil
	}
	var existing *QuotaOrCapacityError
	if errors.As(err, &existing) && existing != nil {
		return existing
	}
	msg := strings.TrimSpace(unicodeJSONUnescaper.Replace(err.Error()))
	if msg == "" {
		return nil
	}
	for _, p := range terminalQuotaPatterns {
		if p.MatchString(msg) {
			return &QuotaOrCapacityError{Kind: QuotaKindTerminalQuota, Err: err}
		}
	}
	if !transientRetryHintPattern.MatchString(msg) {
		for _, p := range genericQuotaExceededPatterns {
			if p.MatchString(msg) {
				return &QuotaOrCapacityError{Kind: QuotaKindTerminalQuota, Err: err}
			}
		}
	}
	for _, p := range capacityRateLimitPatterns {
		if p.MatchString(msg) {
			return &QuotaOrCapacityError{Kind: QuotaKindCapacityRateLimit, Err: err}
		}
	}
	return nil
}

// wrapQuotaOrCapacityError ensures err carries *QuotaOrCapacityError when
// classified, without double-wrapping an existing instance.
func wrapQuotaOrCapacityError(err error) error {
	if err == nil {
		return nil
	}
	var existing *QuotaOrCapacityError
	if errors.As(err, &existing) {
		return err
	}
	if q := ClassifyQuotaOrCapacityError(err); q != nil {
		return fmt.Errorf("%w", q)
	}
	return err
}

// isRetryableUpstream reports whether an upstream error is worth retrying
// verbatim on the backoff schedule. Context-overflow, vision/payload, and
// terminal quota/billing rejections are NEVER retried verbatim here — once
// agent.go's finite compaction/shedding passes are exhausted, they fail fast
// instead of looping.
func isRetryableUpstream(err error) bool {
	if err == nil {
		return false
	}
	if IsContextOverflow(err) {
		return false
	}
	if ClassifyVisionOrPayloadError(err) != nil {
		return false
	}
	if q := ClassifyQuotaOrCapacityError(err); q != nil && q.IsTerminalQuota() {
		return false
	}
	msg := err.Error()
	for _, p := range nonRetryablePatterns {
		if p.MatchString(msg) {
			return false
		}
	}
	return true
}
