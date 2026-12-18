package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode"

	"indirect/indirect-code-daemon/packages/provider"
)

// ContinueNudgeText is the synthetic user message the agent loop appends
// when the model returns a terminal stop with no visible text and no tool
// calls (typically a thinking-only early stop): instead of ending the
// turn, the loop nudges the model to continue. Frontends hide user
// messages whose trimmed text is wrapped in <system-reminder>...</system-reminder>
// (same idea as TODO activity, which is also transcript-real but display-hidden).
const ContinueNudgeText = "<system-warn>Automated system notice (not from the user): Your previous response was empty or interrupted. Continue your work silently using tools.</system-warn>"

// completionNudgeTemplate is the discarded-text nudge. The turn-ending tool
// name is spliced in by the loop (a.CompletionTool), so the nudge always
// names the tool the model can actually call.
const completionNudgeTemplate = "<system-warn>Automated system notice (not from the user): Your conversational text was discarded; the user cannot read it and it is not saved in your context. If the ENTIRE request is finished (every requested change implemented and validated) or the user only asked a question, call %s with final_message_to_user — that parameter is the only text the user reads. Never call it after an intermediate step. If you need user input, call question. Otherwise, keep working silently through tools, using the summary tool for progress updates.</system-warn>"

const DiscardedTextNudge = "<system-warn>Automated system notice (not from the user): You are sending too much conversational text alongside tool calls. That text is discarded; the user cannot read it and it is not saved in your context. Use reasoning for private thoughts, summary for progress updates, question for user input, and the current mode's completion tool with final_message_to_user for your final response. Continue silently through tools.</system-warn>"

// DefaultLongThinkingNudgeAfter is the per-step thinking duration threshold
// above which the agent loop injects LongThinkingNudgeText before the next
// model call.
const DefaultLongThinkingNudgeAfter = 4 * time.Minute

// LongThinkingNudgeText is the synthetic <system-reminder> appended after a
// single model step spends at least LongThinkingNudgeAfter thinking. It is
// transcript-real (sent to the provider on the next step; MetaHidden is NOT
// set because filterHidden drops MetaHidden messages before provider calls)
// and display-hidden in the chat UI by the <system-reminder> nudge filter.
const LongThinkingNudgeText = "<system-reminder>\nMinimize thinking tokens. Reason only as much as necessary. Do not loop, re-evaluate correct ideas, or generate long theoretical discussions. Prefer action and verification over endless deliberation. Be concise in both thinking and final response.\n</system-reminder>"

// SummaryWarnNudge is the progress notice of a turn. It grants exactly one
// summary call: every mode with the summary tool starts the turn with the tool
// unavailable, and each notice re-arms it for a single use.
var SummaryWarnNudge = "<system-warn>Automated system notice (not from the user): Multiple tools have been executed without a progress update. Call the summary tool now with 'for_user' (100-500 chars user-facing update) and 'for_me' (your private tracking of next steps/verified items). Do not send conversational text messages.</system-warn>"

// SummaryGateNudge is the second progress notice while the previous one was
// never answered. It also puts every tool except summary on hold until the
// summary call happens.
var SummaryGateNudge = "<system-warn>Automated system notice (not from the user): Multiple progress updates are overdue: this is the SECOND notice of this turn and no summary was recorded after the first one. Until you call the summary tool, EVERY other tool is blocked and will fail. The summary tool is your only usable tool right now: reply with exactly ONE tool call, summary, with 'for_user' (100-500 chars user-facing update) and 'for_me' (your private tracking of next steps/verified items). Do not attempt another tool, do not send conversational text messages.</system-warn>"

// Summary tool name and the text every gate refusal carries. The block prefix
// is a stable contract: the frontend treats it as a synthetic system message
// (never a user bubble), so it must stay in sync with
// web/src/indirect-code/live.ts.
const (
	summaryToolName     = "summary"
	messageUserToolName = "message_user"

	// SummaryGateBlockPrefix opens the tool error returned while the summary
	// gate holds every other tool.
	SummaryGateBlockPrefix = "Blocked: a progress summary is required first. Other tools are on hold until the progress summary is recorded."

	// SummaryGateClosedText is the tool error returned when summary is called
	// before a progress notice arms it, or after that single use is spent.
	SummaryGateClosedText = "The summary tool cannot be used yet: it becomes available only when the runtime requests a progress update. Continue your work silently through tools and record the progress summary when the request arrives."
)

// summaryGate is the per-turn availability state of the summary tool. A notice
// arms exactly one use (credit); a second notice while that credit is still
// unspent escalates to hold, which blocks every tool except summary. A
// successful summary returns the gate to its turn-start state.
type summaryGate struct {
	// credit is the single summary use the latest notice granted. The summary
	// tool runs only while credit is set.
	credit bool
	// hold blocks every tool except summary.
	hold bool
}

// CompletionNudgeText returns the discarded-text nudge naming toolName as the
// turn-ending tool.
func CompletionNudgeText(toolName string) string {
	return fmt.Sprintf(completionNudgeTemplate, toolName)
}

// Count non-whitespace characters across tool responses, independent of chunking.
const discardedTextNudgeThreshold = 500

// maxContinueNudges caps consecutive empty-response nudges per turn so a
// model stuck returning nothing cannot burn requests forever; the turn
// then ends normally.
const maxContinueNudges = 3

// maxCompletionNudges caps consecutive completion-prompt nudges per turn.
const maxCompletionNudges = 3

// SanitizeUserText keeps a user-authored message distinguishable from
// synthetic system prompt nudges: when the trimmed text contains or is wrapped in
// system tags (like <system-reminder>, <system_prompt>, or <system-warn>), the tags are stripped so
// the frontend's nudge filter never hides a real user message and users cannot forge system directives.
func SanitizeUserText(s string) string {
	for _, tag := range []string{"system-reminder", "system_prompt", "system-warn"} {
		open := "<" + tag + ">"
		closeTag := "</" + tag + ">"
		t := strings.TrimSpace(s)
		if strings.HasPrefix(t, open) && strings.HasSuffix(t, closeTag) {
			inner := strings.TrimPrefix(t, open)
			inner = strings.TrimSuffix(inner, closeTag)
			s = strings.TrimSpace(inner)
		}
		if strings.Contains(s, open) || strings.Contains(s, closeTag) {
			res := strings.ReplaceAll(s, open, "")
			res = strings.ReplaceAll(res, closeTag, "")
			s = strings.TrimSpace(res)
		}
	}
	return s
}

// StripLeadingSystemPrompt removes any synthetic leading <system-reminder>...</system-reminder>
// or legacy <system_prompt>...</system_prompt> block from a message (e.g. date/mode directives)
// returning the underlying user text. A message may carry MULTIPLE stacked
// blocks (date + mode + custom directives) — strip all of them, not just
// the first (caught on Windows: fork/resend matching saw the second block
// and the stamp poll never matched).
func StripLeadingSystemPrompt(text string) string {
	for {
		stripped := false
		for _, tag := range []string{"<system-reminder>", "<system_prompt>"} {
			closeTag := "</" + tag[1:]
			trimmed := strings.TrimSpace(text)
			if strings.HasPrefix(trimmed, tag) {
				endIdx := strings.Index(trimmed, closeTag)
				if endIdx != -1 {
					text = strings.TrimSpace(trimmed[endIdx+len(closeTag):])
					stripped = true
				}
			}
		}
		if !stripped {
			return text
		}
	}
}

// Agent is a stateful conversation bound to a provider client, a model,
// and a set of tools.
type Agent struct {
	Client    provider.Client
	Model     string
	System    string
	Tools     Registry
	Reasoning string

	// MaxTokens caps the model's output tokens per turn. Zero leaves
	// the field unset on the provider request, letting each provider
	// apply its own default (which can be conservative, e.g. Bedrock
	// defaults to 4096, truncating long writes/edits). Hosts populate
	// this from the resolved model's MaxOutput so large single-turn
	// responses aren't silently cut off with stopReason=length.
	MaxTokens int

	// SessionID is the conversation id, forwarded to providers that
	// support sticky routing. Empty means omitted.
	SessionID string

	// MaxToolCalls caps provider-executed server-tool calls per turn.
	// Zero leaves the field unset.
	MaxToolCalls int

	// BeforeToolExecute, if set, is called immediately before each
	// tool runs. Returning (allowed=false, reason) short-circuits
	// the call with an error result containing reason. Optionally,
	// returning a non-nil modifiedArgs replaces the JSON args the
	// tool will see, which lets guards redact / augment / patch the
	// model's request without rewriting the transcript. Empty or
	// malformed modifiedArgs is ignored.
	BeforeToolExecute func(call provider.ToolCallBlock) (allowed bool, reason string, modifiedArgs json.RawMessage)

	// BeforeStart replaces the complete system prompt once per runtime session
	// or explicit prompt/model reset, before any turn starts. It is not called
	// for ordinary follow-up messages or tool-loop steps.
	BeforeStart func(context.Context, string) string

	// BeforeTurn, if set, is called before each turn's model call.
	// Returning (allowed=false, reason) aborts the turn; reason is
	// surfaced as an assistant-like status line. Used for rate-
	// limiting, business-hour gates, and deny-by-default setups.
	BeforeTurn func(step int) (allowed bool, reason string)

	// BeforeRequest refreshes runtime configuration on the agent goroutine before
	// every provider request, including retries. In-flight requests are untouched.
	// Kept as-is: it mutates runtime config, not message context.
	BeforeRequest func(context.Context) error

	// SummaryNudgeExtra, when set, supplies host state text folded
	// into every SECOND progress-summary notice of a turn (the 2nd,
	// 4th, ... notice; odd notices stay plain). It runs on the agent
	// goroutine at notice time, so it can read live host state; an
	// empty return adds nothing.
	SummaryNudgeExtra func() string

	// CompletionTool selects the tool-only response protocol. When nonempty,
	// free assistant text is discarded at ingress, before events or persistence.
	// Thinking and tool content survive. Empty enables conversational text.
	// Hosts refresh this alongside the tool registry before each request.
	CompletionTool string

	// DisableSummaryTool disables the per-turn summary gate and periodic
	// summary progress nudges (used on child/worker agents).
	DisableSummaryTool bool

	// LongThinkingNudgeAfter configures the per-step thinking duration threshold
	// at or above which the loop appends LongThinkingNudgeText before the next
	// LLM call. Zero selects DefaultLongThinkingNudgeAfter (4 minutes); any
	// negative value disables the nudge.
	LongThinkingNudgeAfter time.Duration

	// OnNaturalStop, if set, is invoked right before runLoop emits EvDone{}
	// on a natural stop (no tool calls, not cancelled/aborted, after empty/
	// completion nudges). Returning (nudge != "", done == false) appends nudge
	// and continues the loop instead of finishing the turn.
	OnNaturalStop func(ctx context.Context, lastMsg provider.Message) (nudge string, done bool)

	// MaxRateLimitRetries, when > 0, caps consecutive retries for transient
	// rate-limit / capacity rejections (QuotaKindCapacityRateLimit) before
	// returning a structured *QuotaOrCapacityError instead of spinning in
	// long backoff. Zero keeps the default unlimited retry schedule.
	MaxRateLimitRetries int

	// CompactionExtraContext, when set, supplies live host context (such as
	// an active <subagents> snapshot) preserved across compaction summaries.
	CompactionExtraContext func() string

	// RetrySchedule overrides the backoff between upstream attempts (nil
	// selects the default schedule). The last entry repeats forever: a
	// retryable upstream failure never ends the turn — only success or
	// context cancellation (user stop / shutdown) does.
	RetrySchedule []time.Duration

	// OnEvent, if set, mirrors every AgentEvent the loop emits to
	// this callback in addition to the per-Prompt sink. Used by the
	// extension manager to fan events out to subscribed extensions
	// without each caller having to compose sinks manually.
	OnEvent func(AgentEvent)

	// OnMessageAppended, if set, fires every time a message is
	// appended to the in-memory transcript by the agent loop — the
	// initial user prompt, each finalised assistant message, and
	// each tool-results message. Derived context (provider image
	// mirrors) never fires this hook: it exists only in the
	// request, never in the transcript.
	// Hosts wire this to the on-disk session so that turns are
	// durable as soon as they happen, instead of only being
	// flushed on a clean exit.
	OnMessageAppended func(provider.Message)

	// TurnIndex is the host's current turn sequence, stamped onto every
	// message the agent appends (user, assistant, tool). Unique per
	// session only. Hosts set it before each turn; zero leaves
	// messages unstamped (readers derive boundaries).
	TurnIndex int
	// PersistentTurns keeps daemon tasks alive across provider/compaction
	// failures and per-request deadlines. The parent context owns Stop.
	// Completion tools or exhausted consecutive nudge budgets end a task;
	// failed requests retry with backoff without spending the nudge budget.
	PersistentTurns bool

	// OnUsage, if set, fires after every turn's usage row arrives,
	// carrying the cumulative usage for the session. Hosts wire
	// this to the on-disk session so the persisted total stays
	// current and a crash recovers the right cost figure.
	OnUsage func(cumulative provider.Usage)

	// OnCompactionState, if set, fires after every successful Compact
	// with the new incremental chain head (previous summary + merged
	// file ops + KeepFrom anchor + count). Hosts persist it on the
	// session record so the next summarization — even after a restart —
	// is an update, not a from-scratch re-summary, and so projection
	// can re-derive the compacted context.
	// This is the ONLY state a host needs to persist for compaction:
	// the transcript log itself is append-only and unchanged.
	OnCompactionState func(state *CompactionState)

	// AutoCompact, if set, runs before EVERY model request of the
	// agent loop — including mid-loop between tool batches — so a
	// long run compacts proactively instead of burning a failed
	// overflowing request first. The hook owns the window/threshold
	// policy (hosts know the model); it typically calls
	// a.MaybeAutoCompact. Returning an error aborts the loop. Runs
	// outside a.mu, so the hook may call any Agent method.
	AutoCompact func(ctx context.Context, sink func(AgentEvent)) error

	// MaxWireImages, KeepWireImages, and MaxWireImageBytes tune the live-image
	// hysteresis wire window (zero values select DefaultMaxWireImages=16,
	// DefaultKeepWireImages=10, DefaultMaxWireImageBytes=24MiB).
	MaxWireImages     int
	KeepWireImages    int
	MaxWireImageBytes int

	// RequestMessages, if set, transforms the request-only message list
	// right before it goes to the provider. The daemon uses it to inject
	// the ephemeral <skill></skill> prefix before the current turn's
	// message: it is computed per request and NEVER feeds back into the
	// transcript, so skill prefixes never pollute the persisted history.
	// Runs inside a.mu (keep it fast and pure).
	RequestMessages func([]provider.Message) []provider.Message

	// Preparation caches the effective prompt separately from its unmodified
	// base so a model or session reset cannot stack extension appendices.
	startPrepared                                    bool
	startGeneration                                  uint64
	startBase, startSystem, startModel, startSession string

	mu       sync.Mutex
	messages []provider.Message
	// baseMsgIdx is the global raw transcript index corresponding to messages[0]
	// when a host trims older compacted prefix turns out of resident RAM.
	// Zero means messages starts at global index 0.
	baseMsgIdx int
	// compactionState is the incremental chain head. Seeded from the session file on resume
	// (SeedCompactionState) and advanced by every Compact call.
	compactionState *CompactionState
	// contextWindow caches the last known model context window reported to
	// MaybeAutoCompactAt so Tier-2 merge checks can enforce the 15% cap.
	contextWindow int
	// rev increments whenever the transcript slice is replaced or a
	// message is appended. The UI uses it as a cheap redraw cache key
	// so typing doesn't copy/rebuild a long transcript on
	// every keypress.
	rev  uint64
	cost CostTracker

	// recentToolKeys is the sliding loop-prevention window: the last
	// toolLoopWindow non-exempt call keys (name+arguments), oldest first.
	recentToolKeys []string

	// summaryGate is the per-turn summary availability state. It is reset by
	// every runLoop (so a resumed turn restarts clean) and owned by the same
	// mutex as the transcript, because tool execution reads it from the tool
	// goroutine.
	summaryGate summaryGate
}

// NewAgent returns an Agent with sensible defaults.
func NewAgent(client provider.Client, model, system string, tools Registry) *Agent {
	a := &Agent{
		Client: client,
		Model:  model,
		System: system,
		Tools:  tools,
	}
	// NewAgent enables the tool-only protocol when the registry carries the
	// single turn-ending tool. Without it the agent keeps conversational text.
	if _, ok := tools["finish_entire_request"]; ok {
		a.CompletionTool = "finish_entire_request"
	}
	return a
}

// Messages returns a copy of the effective model context: the
// append-only history projected through the compaction chain head
// (latest summary + kept tail). Use History for the full log.
func (a *Agent) Messages() []provider.Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := projectMessagesAt(append([]provider.Message(nil), a.messages...), a.baseMsgIdx, a.compactionStateLocked())
	return append([]provider.Message(nil), out...)
}

// SetBaseMsgIdx sets the global raw transcript offset corresponding to
// Messages/History index 0 when older compacted turns have been trimmed from RAM.
func (a *Agent) SetBaseMsgIdx(n int) {
	if n < 0 {
		n = 0
	}
	a.mu.Lock()
	a.baseMsgIdx = n
	a.rev++
	a.mu.Unlock()
}

// BaseMsgIdx returns the global raw transcript offset of History()[0].
func (a *Agent) BaseMsgIdx() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.baseMsgIdx
}

// History returns a copy of the full append-only transcript — every
// message ever appended, including ones the compaction chain has
// summarized away. The history is the source of truth persisted by
// hosts; the model never sees it
// directly, only its projection.
func (a *Agent) History() []provider.Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]provider.Message, len(a.messages))
	copy(out, a.messages)
	return out
}

// ContextSnapshot returns the provider-neutral inputs that make up the
// current model context. Hosts use the snapshot for read-only inspection
// and token estimation without racing a tool-registry replacement or
// transcript append. Messages reflect the actual post-projection,
// post-filter, post-ViewLatch, and post-RequestMessages context.
func (a *Agent) ContextSnapshot() (system string, tools []provider.Tool, messages []provider.Message) {
	a.mu.Lock()
	defer a.mu.Unlock()
	msgs := a.BuildContextLocked()
	if a.RequestMessages != nil {
		msgs = a.RequestMessages(msgs)
	}
	messages = append([]provider.Message(nil), msgs...)
	return a.System, a.Tools.Specs(), messages
}

// Revision returns a monotonically increasing transcript version.
// It is cheap to query and changes whenever Messages() would return
// different transcript content because of append/set operations.
func (a *Agent) Revision() uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.rev
}

// SetTools swaps the tool registry. Used by /reload-ext to hand
// the agent a fresh registry after extension subprocesses have been
// respawned (and their freshly-registered tools merged in).
func (a *Agent) SetTools(reg Registry) {
	a.mu.Lock()
	a.Tools = reg
	a.mu.Unlock()
}

// SetMessages replaces the append-only history (used when resuming a
// session). Pair with SeedCompactionState so projection can re-derive
// the effective context; the slice must be the full log, not an
// already-compacted view.
func (a *Agent) SetMessages(msgs []provider.Message) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.messages = append(a.messages[:0], msgs...)
	if len(msgs) == 0 {
		a.resetStartLocked()
	}
	a.rev++
}

// AppendUserContext adds a user-role message to the transcript without
// starting a model turn. Hosts use it for context gathered outside the agent
// loop, such as the output of an explicitly invoked shell command.
func (a *Agent) AppendUserContext(text string, meta map[string]string) {
	msg := provider.Message{
		Role:    provider.RoleUser,
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Time:    time.Now(),
		Meta:    meta,
	}
	a.stampTurn(&msg)
	a.mu.Lock()
	a.messages = append(a.messages, msg)
	a.rev++
	a.mu.Unlock()
	a.fireMessageAppended(msg)
}

// Cost returns the cumulative usage.
func (a *Agent) Cost() provider.Usage {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cost.Total
}

// SeedCost sets the cumulative usage as a baseline before the first
// turn runs. Used when transferring state from another agent (model
// or provider switch) so the running cost meter doesn't reset to 0.
func (a *Agent) SeedCost(u provider.Usage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cost.Seed(u)
}

// LastTurnUsage returns the per-turn usage of the most recent
// completed turn. Metrics only (per-turn usage event for the UI):
// it never drives context occupancy, which is always counted locally.
func (a *Agent) LastTurnUsage() provider.Usage {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cost.LastTurn
}

// SeedLastTurnUsage primes the per-turn snapshot. Used on resume so
// the per-turn usage event reflects the last turn in the session file
// instead of starting at zero.
func (a *Agent) SeedLastTurnUsage(u provider.Usage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cost.LastTurn = u
}

// AddSubagentUsage atomically folds subagent usage into both the cumulative
// session total and the active turn's LastTurn usage snapshot.
func (a *Agent) AddSubagentUsage(delta provider.Usage) (total, last provider.Usage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cost.hasTotal {
		a.cost.Total = a.cost.Total.Add(delta)
	} else {
		a.cost.Total = delta
		a.cost.hasTotal = true
	}
	a.cost.LastTurn = a.cost.LastTurn.Add(delta)
	return a.cost.Total, a.cost.LastTurn
}

// stampTurn tags m with the current turn before it joins the transcript.
// An already-stamped message keeps its id (fork prefixes, repairs).
func (a *Agent) stampTurn(m *provider.Message) {
	if m.ID == "" {
		m.ID = provider.NewMessageID()
	}
	if m.TurnIndex == 0 {
		m.TurnIndex = a.TurnIndex
	}
}

// fireMessageAppended invokes OnMessageAppended without holding the
// agent mutex, so the host's persistence callback can take its own
// locks without deadlocking the agent loop. Tolerates a nil hook so
// non-persisting callers (tests, RPC mode) don't have to set it.
func (a *Agent) fireMessageAppended(m provider.Message) {
	a.mu.Lock()
	cb := a.OnMessageAppended
	a.mu.Unlock()
	if cb != nil {
		cb(m)
	}
}

// Prompt sends a user message and runs the agent loop until the model
// stops or an error occurs. Events are delivered via sink in order.
// sink must not block the caller for long; buffer as needed.
func (a *Agent) Prompt(ctx context.Context, text string, images []provider.ImageBlock, sink func(AgentEvent)) error {
	return a.PromptWithMeta(ctx, text, images, nil, sink)
}

// PromptWithMeta preserves host-owned display and attachment metadata alongside
// the provider content. Providers only serialize their supported wire fields.
func (a *Agent) PromptWithMeta(ctx context.Context, text string, images []provider.ImageBlock, meta map[string]string, sink func(AgentEvent)) error {
	if sink == nil {
		sink = func(AgentEvent) {}
	}
	sink = a.wrapSink(sink)
	content := []provider.Content{}
	if text != "" {
		content = append(content, provider.TextBlock{Text: text})
	}
	for _, img := range images {
		content = append(content, img)
	}
	user := provider.Message{Role: provider.RoleUser, Content: content, Time: time.Now(), Meta: meta}
	a.stampTurn(&user)

	a.mu.Lock()
	a.messages = append(a.messages, user)
	a.rev++
	a.mu.Unlock()
	a.fireMessageAppended(user)
	sink(EvUserMessage{Message: user})

	return a.runLoop(ctx, sink)
}

// Continue runs the agent loop against the existing transcript. Used
// after appending tool results manually or to retry.
func (a *Agent) Continue(ctx context.Context, sink func(AgentEvent)) error {
	if sink == nil {
		sink = func(AgentEvent) {}
	}
	sink = a.wrapSink(sink)
	if a.PersistentTurns {
		var assistant provider.Message
		turnCompleted := false
		for _, msg := range a.History() {
			if msg.TurnIndex != a.TurnIndex {
				continue
			}
			switch msg.Role {
			case provider.RoleAssistant:
				assistant = msg
				turnCompleted = msg.Meta["turn_completed"] == "true"
			case provider.RoleUser:
				turnCompleted = false
			case provider.RoleTool:
				if successfulCompletion(a.completionNames(), assistant, msg) {
					sink(EvDone{})
					return nil
				}
				turnCompleted = false
			}
		}
		if turnCompleted {
			sink(EvDone{})
			return nil
		}
	}
	return a.runLoop(ctx, sink)
}

// wrapSink composes the per-call sink with a.OnEvent (if set) so the
// extension manager (or any other observer) sees every AgentEvent
// without having to thread itself through every Prompt callsite.
func (a *Agent) wrapSink(sink func(AgentEvent)) func(AgentEvent) {
	if a.OnEvent == nil {
		return sink
	}
	obs := a.OnEvent
	return func(ev AgentEvent) {
		obs(ev)
		sink(ev)
	}
}

func (a *Agent) runLoop(ctx context.Context, sink func(AgentEvent)) error {
	// Unbounded by design: a turn runs until the model stops asking
	// for more work or the context is cancelled. Provider errors
	// retry forever on the backoff schedule — only AI conclusion or
	// user cancel (context cancellation) ends a turn.
	nudges := 0
	summaryNotices := 0
	completionNudges := 0
	completedInTurn := false
	lastBatchHadMessageUser := false
	preparationAttempt := 0
	lastSummaryAt := time.Now()
	toolsSinceSummary := 0
	discardedSinceNudge := 0
	// Every turn restarts with the summary tool unavailable: a notice arms it
	// for one use, a second unanswered notice blocks every other tool.
	a.resetSummaryGate()
	for step := 1; ; step++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Preparation is cached across steps and user messages. Only an
		// explicit prompt/model/session change invokes BeforeStart again.
		if err := a.prepareStart(ctx); err != nil {
			// Configuration may be repaired while the same task is waiting.
			// A failed request does not impersonate an explicit Stop.
			if a.PersistentTurns && ctx.Err() == nil {
				delay := a.retryDelay(preparationAttempt)
				preparationAttempt++
				sink(EvRetry{Attempt: preparationAttempt, Delay: delay, Err: err})
				if err := sleepRetry(ctx, delay); err != nil {
					return err
				}
				continue
			}
			sink(EvDone{})
			return err
		}
		// Dehydrate older screenshots beyond MaxWireImages BEFORE autoCompact
		// evaluates ContextTokens so a burst of 6–10 screenshot reads reclaims
		// older raw-image tokens first instead of triggering premature compaction
		// with un-evicted raw images.
		a.prepareWireImagesWithProgress(ctx, func(string) {
			if sink != nil {
				sink(EvToolProgress{Text: ""})
			}
		})
		if err := ctx.Err(); err != nil {
			return err
		}
		// Proactive in-run compaction, evaluated before EVERY model
		// response — including mid-run, right after tool results.
		// Evaluated inside the loop instead of
		// only at turn boundaries. The hook owns the window policy;
		// core provides MaybeAutoCompact as the trigger.
		a.mu.Lock()
		autoCompact := a.AutoCompact
		a.mu.Unlock()
		if autoCompact != nil {
			if err := autoCompact(ctx, sink); err != nil {
				// Keep the task recoverable while compaction retries.
				if a.PersistentTurns && ctx.Err() == nil {
					delay := a.retryDelay(preparationAttempt)
					preparationAttempt++
					sink(EvRetry{Attempt: preparationAttempt, Delay: delay, Err: err})
					if err := sleepRetry(ctx, delay); err != nil {
						return err
					}
					continue
				}
				sink(EvDone{})
				return err
			}
		}

		preparationAttempt = 0
		sink(EvTurnStart{Step: step})
		if a.BeforeTurn != nil {
			if allowed, reason := a.BeforeTurn(step); !allowed {
				if reason == "" {
					reason = "turn blocked by extension guard"
				}
				sink(EvTurnEnd{Stop: provider.StopError, Err: fmt.Errorf("%s", reason)})
				sink(EvDone{})
				return nil
			}
		}

		var (
			stop                provider.StopReason
			assistantMsg        provider.Message
			discardedChars      int
			thinkingTime        time.Duration
			err                 error
			overflowPasses      int
			visionShedPasses    int
			opaque400ShedPasses int
		)
		for attempt := 0; ; attempt++ {
			stop, assistantMsg, discardedChars, thinkingTime, err = a.oneTurnStep(ctx, sink)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				break
			}
			pulseProgress := func(string) {
				if sink != nil {
					sink(EvToolProgress{Text: ""})
				}
			}
			// Reactive multimodal & payload-cliff shedding (up to 3 passes per step).
			if visionShedPasses < 3 {
				if vErr := ClassifyVisionOrPayloadError(err); vErr != nil {
					currentLive := a.liveWireImageCount()
					switch vErr.Kind {
					case KindVisionUnsupported:
						if currentLive > 0 {
							zero := 0
							evicted, _ := a.shedWireImagesReactiveWithProgress(ctx, &zero, 0, true, pulseProgress)
							if ctx.Err() != nil {
								err = ctx.Err()
								stop = provider.StopAborted
								break
							}
							if evicted > 0 {
								visionShedPasses++
								sink(EvToolProgress{Text: "Model does not support inline images — summarizing images and retrying…"})
								if !a.PersistentTurns {
									a.dropLastAssistantMessage()
								}
								continue
							}
						}
					case KindImageCountCap:
						if currentLive > 0 {
							capVal := currentLive / 2
							if vErr.HasMax {
								capVal = vErr.MaxAllowed
							}
							if capVal >= currentLive {
								capVal = currentLive - 1
							}
							if capVal < 0 {
								capVal = 0
							}
							evicted, _ := a.shedWireImagesReactiveWithProgress(ctx, &capVal, capVal, capVal == 0, pulseProgress)
							if ctx.Err() != nil {
								err = ctx.Err()
								stop = provider.StopAborted
								break
							}
							if evicted > 0 {
								visionShedPasses++
								sink(EvToolProgress{Text: "Image limit reached — summarizing older images and retrying…"})
								if !a.PersistentTurns {
									a.dropLastAssistantMessage()
								}
								continue
							}
						}
					case KindImagePayloadTooLarge:
						if currentLive > 0 {
							nextKeep := currentLive / 2
							if currentLive <= 1 {
								nextKeep = 0
							}
							evicted, _ := a.shedWireImagesReactiveWithProgress(ctx, nil, nextKeep, nextKeep == 0, pulseProgress)
							if ctx.Err() != nil {
								err = ctx.Err()
								stop = provider.StopAborted
								break
							}
							if evicted > 0 {
								visionShedPasses++
								sink(EvToolProgress{Text: "Payload too large — summarizing older images and retrying…"})
								if !a.PersistentTurns {
									a.dropLastAssistantMessage()
								}
								continue
							}
						}
					}
					if ctx.Err() != nil {
						break
					}
				}
			}
			// Bounded reactive fallback for opaque HTTP 400 invalid_request_error
			// responses while live wire images are still in flight (e.g. an upstream
			// with an undocumented image cap or strict image validator returning a
			// generic 400 body). Sheds live wire images to visual digests without
			// permanently latching LearnedMaxImages=0 and retries at most once.
			if opaque400ShedPasses < 1 && isOpaqueBadRequestError(err) {
				if currentLive := a.liveWireImageCount(); currentLive > 0 {
					evicted, _ := a.shedWireImagesReactiveWithProgress(ctx, nil, 0, false, pulseProgress)
					if ctx.Err() != nil {
						err = ctx.Err()
						stop = provider.StopAborted
						break
					}
					if evicted > 0 {
						opaque400ShedPasses++
						sink(EvToolProgress{Text: "Request rejected with images attached — summarizing images and retrying…"})
						if !a.PersistentTurns {
							a.dropLastAssistantMessage()
						}
						continue
					}
				}
			}
			// Reactive recovery: if the provider rejected due to context overflow,
			// run up to 2 escalating compaction/latching passes (learning the real
			// upstream context ceiling, skipping warm-prefix re-uploads, shedding
			// wire images, latching oversized tool outputs, and rolling up FoldBlocks)
			// before terminating finitely if still overflowing.
			if IsContextOverflow(err) {
				learnedWin := a.noteOverflowCeiling(err)
				if overflowPasses < 2 {
					overflowPasses++
					sink(EvToolProgress{Text: "Context limit reached — compacting older context…"})
					keepBudget := CompactionKeepRecentTokens / 2
					if learnedWin > 0 && learnedWin/4 < keepBudget {
						keepBudget = max(2048, learnedWin/4)
					}
					imgKeep := 2
					latchBudget := keepBudget
					if overflowPasses > 1 {
						keepBudget = 512
						latchBudget = 1
						imgKeep = 0
					}
					shedCount, _ := a.shedWireImagesReactiveWithProgress(ctx, nil, imgKeep, overflowPasses > 1, pulseProgress)
					if ctx.Err() != nil {
						err = ctx.Err()
						stop = provider.StopAborted
						break
					}
					summary, compactErr := a.CompactOverflow(ctx, keepBudget, pulseProgress)
					if ctx.Err() != nil {
						err = ctx.Err()
						stop = provider.StopAborted
						break
					}
					compacted := compactErr == nil && summary != ""
					latched := false
					if !compacted || overflowPasses > 1 {
						latched = a.latchOverflowTail(latchBudget)
					}
					rolledUp := false
					if overflowPasses > 1 {
						rolledUp = a.forceRollupActiveBlocks()
					}
					if compacted || latched || shedCount > 0 || rolledUp {
						if !a.PersistentTurns {
							a.dropLastAssistantMessage()
						}
						continue
					}
				}
				break
			}
			if ClassifyVisionOrPayloadError(err) != nil {
				break
			}
			if errors.Is(err, ErrRepetitionLoop) {
				if attempt >= maxRepetitionLoopRetries {
					err = fmt.Errorf("%w: terminated after %d retries", err, maxRepetitionLoopRetries)
					break
				}
				sink(EvToolProgress{Text: "Repetition detected — retrying response…"})
			}
			if ctx.Err() != nil || !a.canRetryError(err, attempt) {
				if qErr := ClassifyQuotaOrCapacityError(err); qErr != nil {
					err = wrapQuotaOrCapacityError(err)
				}
				break
			}
			if !a.PersistentTurns {
				a.dropLastAssistantMessage()
			}
			delay := a.retryDelay(attempt)
			sink(EvRetry{Attempt: attempt + 1, Delay: delay, Err: err})
			if sleepErr := sleepRetry(ctx, delay); sleepErr != nil {
				sink(EvTurnEnd{Stop: provider.StopError, Err: sleepErr})
				return sleepErr
			}
		}
		sink(EvTurnEnd{Stop: stop, Err: err})
		if err != nil {
			return err
		}

		longThinking := a.exceededLongThinking(thinkingTime)

		if stop == provider.StopToolUse {
			// Real progress: the model asked for more work, so the
			// empty-response nudge budget renews from here.
			nudges = 0
			completionNudges = 0
			for _, c := range assistantMsg.Content {
				if tc, ok := c.(provider.ToolCallBlock); ok {
					if !a.PersistentTurns && a.isCompletionCall(tc.Name) {
						completedInTurn = true
					}
				}
			}
			// Execute each client tool call, append a single tool-results message, continue.
			toolMsg, hadError, endTurn := a.executeToolsBatch(ctx, assistantMsg, sink)
			if !a.PersistentTurns && len(toolMsg.Content) > 0 {
				a.appendToolMessage(toolMsg)
			}
			// Note: the provider image mirror (openai/openai-codex) is
			// derived per-turn inside BuildContext now — it is request-only
			// and never appended to the transcript.
			// If context was cancelled during tool execution, bail out.
			if err := ctx.Err(); err != nil {
				sink(EvDone{})
				return err
			}
			_ = hadError
			if endTurn {
				if a.OnNaturalStop != nil && ctx.Err() == nil {
					if nudge, done := a.OnNaturalStop(ctx, assistantMsg); !done && strings.TrimSpace(nudge) != "" {
						if longThinking {
							a.appendThinkingNudge(sink)
						}
						a.appendNudge(nudge, sink)
						continue
					}
				}
				sink(EvDone{})
				return nil
			}
			if a.PersistentTurns && successfulCompletion(a.completionNames(), assistantMsg, toolMsg) {
				sink(EvDone{})
				return nil
			}
			if longThinking {
				a.appendThinkingNudge(sink)
			}
			discardedSinceNudge += discardedChars
			if discardedSinceNudge >= discardedTextNudgeThreshold {
				discardedSinceNudge = 0
				a.appendNudge(DiscardedTextNudge, sink)
			}

			hadSummary := false
			hadMessageUser := false
			for _, content := range toolMsg.Content {
				if res, ok := content.(provider.ToolResultBlock); ok {
					isSummaryRes := false
					for _, c := range assistantMsg.Content {
						if tc, ok := c.(provider.ToolCallBlock); ok && tc.ID == res.CallID && !res.IsError {
							if tc.Name == summaryToolName {
								hadSummary = true
								isSummaryRes = true
								break
							}
							if tc.Name == messageUserToolName {
								hadMessageUser = true
								break
							}
						}
					}
					if !isSummaryRes {
						toolsSinceSummary++
					}
				}
			}
			lastBatchHadMessageUser = hadMessageUser
			if hadSummary {
				toolsSinceSummary = 0
				lastSummaryAt = time.Now()
				a.clearSummaryGate()
			}

			a.mu.Lock()
			_, hasSummaryTool := a.Tools[summaryToolName]
			disableSummary := a.DisableSummaryTool
			a.mu.Unlock()
			if !disableSummary && hasSummaryTool && ((time.Since(lastSummaryAt) >= 60*time.Second && toolsSinceSummary >= 15) || toolsSinceSummary >= 30) {
				toolsSinceSummary = 0
				lastSummaryAt = time.Now()
				summaryNotices++
				a.appendNudge(summaryNoticeText(a.grantSummaryUse(), summaryNotices, a.SummaryNudgeExtra), sink)
			}

			continue
		}

		// Terminal stop (end, length, error, aborted).
		if ctx.Err() != nil || stop == provider.StopAborted {
			sink(EvDone{})
			if a.PersistentTurns {
				return ctx.Err()
			}
			return nil
		}

		hasText := discardedChars > 0 || strings.TrimSpace(extractText(assistantMsg)) != ""

		// An empty terminal response — no tool calls and no visible text after trim,
		// typically a thinking-only early stop — does NOT end the turn:
		// append a hidden user nudge and ask the model again, so the
		// turn only completes on real output. Capped per turn; cancelled
		// and aborted turns still end immediately.
		// Exception: when CompletionTool is empty (e.g. a subagent) and the
		// immediately preceding tool batch delivered a message_user reply, an
		// empty terminal stop is a clean finish rather than an accidental drop.
		answeredViaMessageTool := a.CompletionTool == "" && lastBatchHadMessageUser
		if !hasText && !completedInTurn && !answeredViaMessageTool && nudges < maxContinueNudges {
			nudges++
			if longThinking {
				a.appendThinkingNudge(sink)
			}
			a.appendNudge(ContinueNudgeText, sink)
			continue
		}

		// Discarded speech is not an empty response: ask for the active mode's
		// completion tool, without retaining the speech to make that decision.
		if hasText && !completedInTurn && completionNudges < maxCompletionNudges {
			// One turn-ending tool in every mode: the nudge names it
			// directly instead of switching on a mode-specific name.
			completionNudgeText := ""
			if a.CompletionTool != "" {
				completionNudgeText = CompletionNudgeText(a.CompletionTool)
			}

			if completionNudgeText != "" {
				completionNudges++
				discardedSinceNudge = 0
				if longThinking {
					a.appendThinkingNudge(sink)
				}
				a.appendNudge(completionNudgeText, sink)
				continue
			}
		}

		if a.OnNaturalStop != nil && ctx.Err() == nil {
			if nudge, done := a.OnNaturalStop(ctx, assistantMsg); !done && strings.TrimSpace(nudge) != "" {
				if longThinking {
					a.appendThinkingNudge(sink)
				}
				a.appendNudge(nudge, sink)
				continue
			}
			// Stop hook allowed termination: now mark the final assistant row completed.
			if a.PersistentTurns && a.CompletionTool == "" && strings.TrimSpace(extractText(assistantMsg)) != "" {
				a.mu.Lock()
				for i := len(a.messages) - 1; i >= 0; i-- {
					if a.messages[i].Role == provider.RoleAssistant && a.messages[i].TurnIndex == a.TurnIndex {
						meta := map[string]string{}
						for k, v := range a.messages[i].Meta {
							meta[k] = v
						}
						meta["turn_completed"] = "true"
						a.messages[i].Meta = meta
						break
					}
				}
				a.mu.Unlock()
			}
		}

		sink(EvDone{})
		return nil
	}
}

func (a *Agent) appendNudge(text string, sink func(AgentEvent)) {
	a.appendNudgeWithMeta(text, nil, sink)
}

func (a *Agent) appendNudgeWithMeta(text string, meta map[string]string, sink func(AgentEvent)) {
	nudge := provider.Message{
		Role:    provider.RoleUser,
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Time:    time.Now(),
		Meta:    meta,
	}
	a.stampTurn(&nudge)
	a.mu.Lock()
	a.messages = append(a.messages, nudge)
	a.rev++
	a.mu.Unlock()
	a.fireMessageAppended(nudge)
	sink(EvUserMessage{Message: nudge})
}

func (a *Agent) appendThinkingNudge(sink func(AgentEvent)) {
	// Do NOT set MetaHidden here: filterHidden drops MetaHidden messages from
	// BuildContext() before provider requests. The <system-reminder>...</system-reminder>
	// wrapper keeps the nudge hidden from the chat UI via isSyntheticNudge while
	// remaining transcript-real so the provider receives it.
	a.appendNudgeWithMeta(LongThinkingNudgeText, map[string]string{"thinking_nudge": "true"}, sink)
}

// longThinkingThreshold returns the active per-step thinking threshold.
// Zero selects DefaultLongThinkingNudgeAfter; negative disables the nudge.
func (a *Agent) longThinkingThreshold() time.Duration {
	a.mu.Lock()
	d := a.LongThinkingNudgeAfter
	a.mu.Unlock()
	if d == 0 {
		return DefaultLongThinkingNudgeAfter
	}
	return d
}

func (a *Agent) exceededLongThinking(thinkingTime time.Duration) bool {
	threshold := a.longThinkingThreshold()
	return threshold > 0 && thinkingTime >= threshold
}

const maxRepetitionLoopRetries = 3

// canRetryError reports whether a failed model call is worth another
// attempt. Transient provider errors (rate limits, 5xx, network) retry on the
// backoff schedule; ErrRepetitionLoop retries up to maxRepetitionLoopRetries
// times with backoff before failing cleanly; client rejections (400/auth) and
// context cancellation stop immediately.
func (a *Agent) canRetryError(err error, attempt int) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrRepetitionLoop) {
		return attempt < maxRepetitionLoopRetries
	}
	// Non-retryable upstream rejections: retrying forever burns quota and
	// hangs the turn until the user notices. This includes bad-request
	// errors (400 invalid_request_error — e.g. a model rejecting tools +
	// reasoning, bad params) and auth errors. Rate limits (429) and 5xx
	// still retry forever (transient by nature).
	if !isRetryableUpstream(err) {
		return false
	}
	if a.MaxRateLimitRetries > 0 {
		if qErr := ClassifyQuotaOrCapacityError(err); qErr != nil && attempt >= a.MaxRateLimitRetries {
			return false
		}
	}
	// The caller checks the TURN context before retrying. An individual
	// request deadline/cancellation is not an explicit stop of that turn.
	if a.PersistentTurns {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return true
}

// defaultRetrySchedule is the backoff between upstream attempts: 1s x3,
// 5s x2, 10s x2, 30s x2, 1m x2, 5m x2, 10m x2, 30m x2, then hourly
// forever. Attempts never stop on error — only success or context
// cancellation (user stop / shutdown) ends the turn.
var defaultRetrySchedule = []time.Duration{
	time.Second, time.Second, time.Second,
	5 * time.Second, 5 * time.Second,
	10 * time.Second, 10 * time.Second,
	30 * time.Second, 30 * time.Second,
	time.Minute, time.Minute,
	5 * time.Minute, 5 * time.Minute,
	10 * time.Minute, 10 * time.Minute,
	30 * time.Minute, 30 * time.Minute,
}

const retryScheduleSteady = time.Hour

func (a *Agent) retryDelay(attempt int) time.Duration {
	if sched := a.RetrySchedule; len(sched) > 0 {
		if attempt < len(sched) {
			return sched[attempt]
		}
		return sched[len(sched)-1]
	}
	if attempt < len(defaultRetrySchedule) {
		return defaultRetrySchedule[attempt]
	}
	return retryScheduleSteady
}

func sleepRetry(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (a *Agent) dropLastAssistantMessage() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if n := len(a.messages); n > 0 && a.messages[n-1].Role == provider.RoleAssistant {
		globalDropped := a.baseMsgIdx + n - 1
		a.messages = a.messages[:n-1]
		ShiftCompactionOnDrop(a.compactionState, globalDropped)
		a.rev++
	}
}

// BuildContext derives the request context for the next model call
// from the live transcript without mutating it.
//
// Pipeline: snapshot + projection (FoldBlocks + monotonic ViewLatch) ->
// filterHidden -> repairToolUseResultPairs -> provider image mirror.
//
// Steps after the snapshot are request-only: mirrors never persist
// and never feed back into a.messages. Callers hold no lock; the
// snapshot is taken under mu and every step after that works on the
// copy.
func (a *Agent) BuildContext() []provider.Message {
	a.mu.Lock()
	msgs := projectMessagesAt(append([]provider.Message(nil), a.messages...), a.baseMsgIdx, a.compactionStateLocked())
	clientName := ""
	if a.Client != nil {
		clientName = a.Client.Name()
	}
	a.mu.Unlock()

	return a.buildContextFromLocked(msgs, clientName)
}

// buildContextFromLocked runs the derivation pipeline over an
// already-snapshotted transcript. Both BuildContext (unlocked) and
// BuildContextLocked share it so the pipeline exists in one place.
// Sliding PruneOldToolResults is intentionally NOT run here: monotonic
// ViewLatch inside projectMessages keeps middle bytes 100% cache-stable.
func (a *Agent) buildContextFromLocked(msgs []provider.Message, clientName string) []provider.Message {
	msgs = filterHidden(msgs)
	msgs = repairToolUseResultPairs(msgs)
	msgs = stripOrphanedToolResults(msgs)
	if mirror := mirrorImagesForProvider(clientName, msgs); mirror != nil {
		msgs = append(msgs, *mirror)
	}
	return msgs
}

// noteOverflowCeiling records the real upstream context ceiling learned from a
// context-overflow error so proactive auto-compaction on subsequent steps clamps
// to the concrete target's limit even when a gateway alias advertises more.
func (a *Agent) noteOverflowCeiling(err error) int {
	limit := ParseUpstreamContextLimit(err)
	if limit <= 0 {
		system, tools, msgs := a.ContextSnapshot()
		if used := provider.ContextTokens(system, tools, msgs); used >= 4096 {
			limit = max(4096, used*85/100)
		}
	}
	if limit <= 0 {
		return 0
	}
	a.mu.Lock()
	state := a.compactionStateLocked()
	if state == nil {
		state = &CompactionState{}
	}
	changed := false
	if state.LearnedContextModel != a.Model || state.LearnedContextWindow <= 0 || limit < state.LearnedContextWindow {
		state.LearnedContextWindow = limit
		state.LearnedContextModel = a.Model
		changed = true
	}
	eff := state.LearnedContextWindow
	var onState func(*CompactionState)
	if changed {
		if a.contextWindow <= 0 || eff < a.contextWindow {
			a.contextWindow = eff
		}
		a.setCompactionStateLocked(state)
		a.rev++
		onState = a.OnCompactionState
	}
	a.mu.Unlock()
	if onState != nil {
		onState(a.CompactionChain())
	}
	return eff
}

// forceRollupActiveBlocks consolidates multiple active FoldBlocks into one
// compact mechanical Tier-2 FoldBlock during deep overflow recovery (pass >= 3).
func (a *Agent) forceRollupActiveBlocks() bool {
	a.mu.Lock()
	state := a.compactionStateLocked()
	if state == nil {
		a.mu.Unlock()
		return false
	}
	active := state.ActiveBlocks()
	if len(active) < 2 {
		a.mu.Unlock()
		return false
	}
	var (
		readFiles      []string
		modFiles       []string
		fileSpans      []string
		activatedTools []string
		failedCmds     []FailedCommandSummary
		sourceIDs      []string
		rawToksSum     int
	)
	for _, b := range active {
		readFiles = MergeFileOps(readFiles, b.ReadFiles)
		modFiles = MergeFileOps(modFiles, b.ModifiedFiles)
		fileSpans = MergeFileOps(fileSpans, b.FileSpans)
		activatedTools = MergeFileOps(activatedTools, b.ActivatedTools)
		failedCmds = unionFailedCommands(failedCmds, b.FailedCommands)
		sourceIDs = append(sourceIDs, b.ID)
		rawToksSum += b.RawTokens
	}
	summary := mechanicalTier2Summary(active)
	t2ID := state.allocBlockID()
	t2 := FoldBlock{
		ID:             t2ID,
		Tier:           2,
		StartIdx:       active[0].StartIdx,
		EndIdx:         active[len(active)-1].EndIdx,
		Topic:          deriveTier2Topic(active, summary),
		Summary:        summary,
		ReadFiles:      readFiles,
		ModifiedFiles:  modFiles,
		FileSpans:      fileSpans,
		ActivatedTools: activatedTools,
		FailedCommands: failedCmds,
		SourceBlockIDs: sourceIDs,
		RawTokens:      rawToksSum,
		CreatedAt:      time.Now().UnixMilli(),
	}
	t2.BlockTokens = estimateFoldBlockTokens(t2)
	retireSet := map[string]bool{}
	for _, id := range sourceIDs {
		retireSet[id] = true
	}
	for i := range state.Blocks {
		if retireSet[state.Blocks[i].ID] && state.Blocks[i].RetiredByBlockID == "" {
			state.Blocks[i].RetiredByBlockID = t2ID
		}
	}
	state.Blocks = append(state.Blocks, t2)
	state.Count++
	state.SyncMirrors()
	a.setCompactionStateLocked(state)
	a.rev++
	onState := a.OnCompactionState
	a.mu.Unlock()
	if onState != nil {
		onState(a.CompactionChain())
	}
	return true
}

// latchOverflowTail advances CompactionState.PrunedBefore as a last-resort
// overflow recovery step when no further raw messages can be folded away.
func (a *Agent) latchOverflowTail(protectTokens int) bool {
	a.mu.Lock()
	history := append([]provider.Message(nil), a.messages...)
	baseMsgIdx := a.baseMsgIdx
	state := a.compactionStateLocked()
	if state == nil {
		state = &CompactionState{}
	}
	wm := ComputeLatchWatermarkAt(history, baseMsgIdx, state.KeepFrom, protectTokens)
	if wm <= state.PrunedBefore {
		a.mu.Unlock()
		return false
	}
	state.PrunedBefore = wm
	a.setCompactionStateLocked(state)
	a.rev++
	onState := a.OnCompactionState
	a.mu.Unlock()
	if onState != nil {
		onState(a.CompactionChain())
	}
	return true
}

// BuildContextLocked is BuildContext for callers already holding mu.
// oneTurn uses it so the start-generation check and the transcript
// snapshot stay under the same lock; external callers use
// BuildContext.
func (a *Agent) BuildContextLocked() []provider.Message {
	msgs := projectMessagesAt(append([]provider.Message(nil), a.messages...), a.baseMsgIdx, a.compactionStateLocked())
	clientName := ""
	if a.Client != nil {
		clientName = a.Client.Name()
	}
	return a.buildContextFromLocked(msgs, clientName)
}

// oneTurn calls the LLM once, forwards events, returns the stop reason
// and the assembled assistant message (already appended to the transcript).
func (a *Agent) oneTurn(ctx context.Context, sink func(AgentEvent)) (provider.StopReason, provider.Message, int, error) {
	stop, msg, discarded, _, err := a.oneTurnStep(ctx, sink)
	return stop, msg, discarded, err
}

// oneTurnStep executes a single provider request and also returns the measured
// thinking duration for that step.
func (a *Agent) oneTurnStep(ctx context.Context, sink func(AgentEvent)) (provider.StopReason, provider.Message, int, time.Duration, error) {
	if a.BeforeRequest != nil {
		if err := a.BeforeRequest(ctx); err != nil {
			return provider.StopError, provider.Message{}, 0, 0, err
		}
	}
	a.prepareWireImagesWithProgress(ctx, func(string) {
		if sink != nil {
			sink(EvToolProgress{Text: ""})
		}
	})
	if err := ctx.Err(); err != nil {
		return provider.StopAborted, provider.Message{}, 0, 0, err
	}
	var req provider.Request
	for {
		if err := a.prepareStart(ctx); err != nil {
			return provider.StopError, provider.Message{}, 0, 0, err
		}
		a.mu.Lock()
		// A reset can also arrive after runLoop's preparation, for example
		// while BeforeTurn waits. Validate and snapshot under the same lock
		// so this request never receives an unprepared replacement prompt.
		if a.BeforeStart != nil && !a.startCurrentLocked() {
			a.mu.Unlock()
			continue
		}
		req = provider.Request{
			Model:  a.Model,
			System: a.System,
			// Derived request context: BuildContext snapshots the live
			// transcript and runs the context pipeline (hidden
			// filter -> prune -> repair -> provider mirror).
			// Request-only output never feeds back into a.messages.
			Messages:     a.BuildContextLocked(),
			Tools:        a.Tools.Specs(),
			Reasoning:    a.Reasoning,
			MaxTokens:    a.MaxTokens,
			SessionID:    a.SessionID,
			MaxToolCalls: a.MaxToolCalls,
		}
		if a.RequestMessages != nil {
			req.Messages = a.RequestMessages(req.Messages)
		}
		a.mu.Unlock()
		break
	}
	// BeforeRequest selected the mode for this response. Keep it fixed while streaming.
	discardText := a.CompletionTool != ""
	discardedChars := 0
	guard := NewLoopGuard()
	reqCtx, cancelReq := context.WithCancel(ctx)
	defer cancelReq()

	stream, err := a.Client.Stream(reqCtx, req)
	if err != nil {
		return provider.StopError, provider.Message{}, 0, 0, err
	}

	messageID := provider.NewMessageID()
	sink(EvAssistantStart{ID: messageID})

	var (
		stop     provider.StopReason
		finalErr error
		finalMsg provider.Message
		loopErr  error
	)
	gotDone := false
	var thinkingStart time.Time
	var thinkingTime time.Duration
	var hadThinking bool
	finishThinking := func() {
		if !thinkingStart.IsZero() {
			thinkingTime += time.Since(thinkingStart)
			thinkingStart = time.Time{}
		}
	}

	for ev := range stream {
		switch e := ev.(type) {
		case provider.EventStart:
			// nothing
		case provider.EventTextDelta:
			finishThinking()
			if hit, detail := guard.FeedText(e.Delta); hit {
				loopErr = fmt.Errorf("%w: %s", ErrRepetitionLoop, detail)
				cancelReq()
				break
			}
			if discardText {
				chars := textCharacterCount(e.Delta)
				discardedChars += chars
				sink(EvTextDiscarded{Characters: chars})
			} else {
				sink(EvTextDelta{Delta: e.Delta})
			}
		case provider.EventReasoningDelta:
			hadThinking = true
			if thinkingStart.IsZero() {
				thinkingStart = time.Now()
			}
			if hit, detail := guard.FeedReasoning(e.Delta); hit {
				loopErr = fmt.Errorf("%w: %s", ErrRepetitionLoop, detail)
				cancelReq()
				break
			}
			sink(EvReasoningDelta{Delta: e.Delta})
		case provider.EventToolStart:
			finishThinking()
			sink(EvToolUseStart{ID: e.ID, Name: e.Name})
		case provider.EventToolArgs:
			sink(EvToolUseArgs{ID: e.ID, Delta: e.Delta})
		case provider.EventToolEnd:
			sink(EvToolUseEnd{ID: e.ID})
		case provider.EventUsage:
			a.mu.Lock()
			cum := a.cost.Add(e.Usage)
			onUsage := a.OnUsage
			a.mu.Unlock()
			sink(EvUsage{Usage: e.Usage, Cumulative: cum})
			if onUsage != nil {
				onUsage(cum)
			}
		case provider.EventDone:
			finishThinking()
			gotDone = true
			stop = e.Stop
			finalErr = e.Err
			finalMsg = e.Message
			if discardText {
				content := make([]provider.Content, 0, len(finalMsg.Content))
				chars := 0
				for _, c := range finalMsg.Content {
					if text, ok := c.(provider.TextBlock); ok {
						chars += textCharacterCount(text.Text)
					} else {
						content = append(content, c)
					}
				}
				finalMsg.Content = content
				// Final-only responses still count; streamed text must not count twice.
				discardedChars = max(discardedChars, chars)
			}
		}
	}
	finalMsg.ID = messageID
	finishThinking()
	if loopErr != nil {
		finalErr = loopErr
		stop = provider.StopError
	} else if a.PersistentTurns && finalErr == nil && (!gotDone || stop == provider.StopError || stop == provider.StopAborted) {
		finalErr = io.ErrUnexpectedEOF
	}
	if !hadThinking {
		for _, c := range finalMsg.Content {
			if _, ok := c.(provider.ReasoningBlock); ok {
				hadThinking = true
				break
			}
		}
	}
	if hadThinking || thinkingTime > 0 {
		meta := map[string]string{}
		for k, v := range finalMsg.Meta {
			meta[k] = v
		}
		meta["thinking_ms"] = fmt.Sprintf("%d", max(1, thinkingTime.Milliseconds()))
		finalMsg.Meta = meta
	}

	// Append assistant message to transcript. Aborted turns (Esc / Ctrl+C)
	// produce partial content. Preserve visible text and reasoning, removing
	// only unfinished calls so the next request has no unmatched tool_use.
	keep := len(finalMsg.Content) > 0 && loopErr == nil
	if stop == provider.StopAborted && keep {
		content := []provider.Content{}
		for _, c := range finalMsg.Content {
			if _, ok := c.(provider.ToolCallBlock); !ok {
				content = append(content, c)
			}
		}
		finalMsg.Content = content
		keep = len(content) > 0
	}
	if keep && (!a.PersistentTurns || finalErr == nil || ctx.Err() != nil) {
		// Commit text-mode completion with the response itself when no Stop hook
		// can block termination. When OnNaturalStop is configured, defer stamping
		// turn_completed until after OnNaturalStop approves stopping so a crash
		// mid-continuation never causes Continue() to exit prematurely.
		if a.PersistentTurns && finalErr == nil && ctx.Err() == nil && stop != provider.StopToolUse && strings.TrimSpace(extractText(finalMsg)) != "" {
			if a.CompletionTool == "" && a.OnNaturalStop == nil {
				meta := map[string]string{}
				for key, value := range finalMsg.Meta {
					meta[key] = value
				}
				meta["turn_completed"] = "true"
				finalMsg.Meta = meta
			}
		}
		a.stampTurn(&finalMsg)
		a.mu.Lock()
		a.messages = append(a.messages, finalMsg)
		a.rev++
		a.mu.Unlock()
		a.fireMessageAppended(finalMsg)
		sink(EvAssistantMessage{Message: finalMsg})
		// Now surface tool calls as EvToolCall events so UIs can render them
		// in order before the tool results arrive.
		for _, c := range finalMsg.Content {
			if tc, ok := c.(provider.ToolCallBlock); ok {
				sink(EvToolCall{ID: tc.ID, Name: tc.Name, Args: tc.Arguments})
			}
		}
	}

	return stop, finalMsg, discardedChars, thinkingTime, finalErr
}

// executeTools runs every tool call in the assistant message and returns
// a single tool-role message carrying all results.
func (a *Agent) executeTools(ctx context.Context, msg provider.Message, sink func(AgentEvent)) (provider.Message, bool) {
	toolMsg, hadError, _ := a.executeToolsBatch(ctx, msg, sink)
	return toolMsg, hadError
}

// executeToolsBatch runs every tool call in the assistant message and returns
// a single tool-role message carrying all results, whether any call errored,
// and whether any successful call requested ending the turn cleanly after the
// batch completes.
func (a *Agent) executeToolsBatch(ctx context.Context, msg provider.Message, sink func(AgentEvent)) (provider.Message, bool, bool) {
	var results []provider.Content
	var addedTools []string
	hadError := false
	endTurn := false

	for _, c := range msg.Content {
		tc, ok := c.(provider.ToolCallBlock)
		if !ok || tc.Server {
			continue
		}
		var res ToolResult
		if err := ctx.Err(); err != nil {
			// The turn is cancelled: do not start another side effect. Still
			// emit a result per call so the persisted transcript keeps one
			// tool_result for every tool_use (providers reject orphans).
			res = ToolResult{
				StartedAt: time.Now().UnixMilli(),
				Content:   []provider.Content{provider.TextBlock{Text: "aborted: " + err.Error()}},
				IsError:   true,
			}
			res.Content = WrapToolResultContent(res)
		} else {
			res = a.runOneTool(ctx, tc, sink)
		}
		if res.IsError {
			hadError = true
		} else if res.EndTurn {
			endTurn = true
		}
		results = append(results, provider.ToolResultBlock{
			StartedAt: res.StartedAt, DurationMs: res.DurationMs,
			CallID:  tc.ID,
			Content: res.Content,
			IsError: res.IsError,
			Details: res.Details,
		})
		for _, name := range res.ActivateTools {
			if _, err := a.Tools.Get(name); err == nil && !containsString(addedTools, name) {
				addedTools = append(addedTools, name)
			}
		}
		if a.PersistentTurns {
			// Commit each result before starting another tool. A crash in a later
			// tool cannot erase an earlier completed action from recovery context.
			a.appendToolMessage(provider.Message{Role: provider.RoleTool,
				Content: []provider.Content{results[len(results)-1]}, Time: time.Now(), AddedToolNames: addedTools})
		}
		sink(EvToolResult{ID: tc.ID, Result: res, Details: res.Details})
		if a.PersistentTurns && !res.IsError && a.isCompletionCall(tc.Name) {
			break
		}
	}

	return provider.Message{
		Role:           provider.RoleTool,
		Content:        results,
		Time:           time.Now(),
		AddedToolNames: addedTools,
	}, hadError, endTurn
}

// resetSummaryGate restarts the turn's summary availability: the tool is
// unavailable until a notice arms it again. runLoop calls this at entry, so a
// resumed turn always restarts the state machine clean.
func (a *Agent) resetSummaryGate() {
	a.mu.Lock()
	a.summaryGate = summaryGate{}
	a.mu.Unlock()
}

// grantSummaryUse arms exactly one summary use and returns the notice to send.
// The first unanswered notice grants the use; a further notice while that
// credit is still unspent escalates to hold, where every tool except summary
// is blocked until the summary lands.
func (a *Agent) grantSummaryUse() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.summaryGate.credit {
		a.summaryGate.hold = true
		return SummaryGateNudge
	}
	a.summaryGate.credit = true
	return SummaryWarnNudge
}

// summaryNoticeText folds host extra state into every SECOND summary
// notice of a turn (count 2, 4, ...), inside the system-warn
// envelope. Odd notices, a missing hook and an empty extra all keep
// the plain notice. The hook runs only when its text will be used.
func summaryNoticeText(notice string, count int, extra func() string) string {
	if count%2 != 0 || extra == nil {
		return notice
	}
	text := strings.TrimSpace(extra())
	if text == "" {
		return notice
	}
	if strings.HasSuffix(notice, "</system-warn>") {
		return strings.TrimSuffix(notice, "</system-warn>") + "\n" + text + "\n</system-warn>"
	}
	return notice + "\n" + text
}

// takeSummaryCredit spends the single summary use the latest notice granted.
// It reports whether the call may run; a failed call gives the credit back so
// a validation error does not waste the notice.
func (a *Agent) takeSummaryCredit() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.summaryGate.credit && !a.summaryGate.hold {
		return false
	}
	a.summaryGate.credit = false
	return true
}

// restoreSummaryCredit returns a spent use after a failed summary call.
func (a *Agent) restoreSummaryCredit() {
	a.mu.Lock()
	a.summaryGate.credit = true
	a.mu.Unlock()
}

// clearSummaryGate returns the gate to its turn-start state after a recorded
// summary: summary is unavailable again and any hold is lifted.
func (a *Agent) clearSummaryGate() {
	a.mu.Lock()
	a.summaryGate = summaryGate{}
	a.mu.Unlock()
}

// summaryAllowed reports whether the summary tool may run right now: either
// the latest notice granted its single use, or the hold is active and summary
// is the only way out.
func (a *Agent) summaryAllowed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.summaryGate.credit || a.summaryGate.hold
}

// summaryHoldActive reports whether the gate currently holds every tool
// except summary itself.
func (a *Agent) summaryHoldActive() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.summaryGate.hold
}

// hasSummaryTool reports whether the registry carries the summary tool and
// summary gating is enabled. The whole gate is a no-op without it (talk mode,
// stripped toolsets, child/worker agents).
func (a *Agent) hasSummaryTool() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.DisableSummaryTool {
		return false
	}
	_, ok := a.Tools[summaryToolName]
	return ok
}

// Loop prevention window: a call whose name+arguments already ran
// toolLoopMaxInWindow times within the last toolLoopWindow calls is
// refused. Alternating two identical calls (A B A B A) trips it just
// like three in a row; a key ages out as newer calls push it past
// the window.
const (
	toolLoopWindow      = 12
	toolLoopMaxInWindow = 2
)

// toolLoopExempt names polling/coordination tools whose identical repetition is
// the intended use (reading or waiting on background jobs, subagents, or swarm).
func toolLoopExempt(name string) bool {
	switch name {
	case "bg_check", "bg_await",
		"manage_subagents", "await_subagents",
		"read_board", "swarm_wait", "swarm":
		return true
	}
	return false
}

func (a *Agent) runOneTool(ctx context.Context, tc provider.ToolCallBlock, sink func(AgentEvent)) ToolResult {
	summaryCall := tc.Name == summaryToolName

	// Summary gate: the tool is unusable until a progress notice arms it, and
	// after a second unanswered notice every other tool is on hold. Checked
	// first so the model always sees the actionable message instead of a side
	// effect, and so a refused call never feeds the loop detector. Without a
	// summary tool in the registry the gate never engages.
	if a.hasSummaryTool() {
		if summaryCall {
			if !a.summaryAllowed() {
				return ToolResult{
					Content: []provider.Content{provider.TextBlock{Text: SummaryGateClosedText}},
					IsError: true,
				}
			}
		} else if a.summaryHoldActive() {
			return ToolResult{
				Content: []provider.Content{provider.TextBlock{
					Text: SummaryGateBlockPrefix + " Call the summary tool now (for_user, for_me); every other tool is blocked until the progress summary is recorded.",
				}},
				IsError: true,
			}
		}
	}

	if !toolLoopExempt(tc.Name) {
		callKey := tc.Name + ":" + string(tc.Arguments)
		a.mu.Lock()
		seen := 0
		for _, k := range a.recentToolKeys {
			if k == callKey {
				seen++
			}
		}
		a.recentToolKeys = append(a.recentToolKeys, callKey)
		if len(a.recentToolKeys) > toolLoopWindow {
			a.recentToolKeys = a.recentToolKeys[len(a.recentToolKeys)-toolLoopWindow:]
		}
		a.mu.Unlock()

		if seen >= toolLoopMaxInWindow {
			return ToolResult{
				Content: []provider.Content{provider.TextBlock{
					Text: fmt.Sprintf("Loop prevention: tool %q was already called %d times with identical arguments within the last %d tool calls. Stop repeating the same call. Inspect previous outputs (for background jobs, read the finished job with bg_check) and change strategy.", tc.Name, seen, toolLoopWindow),
				}},
				IsError: true,
			}
		}
	}

	tool, err := a.Tools.Get(tc.Name)
	if err != nil {
		return ToolResult{
			Content: []provider.Content{provider.TextBlock{Text: err.Error()}},
			IsError: true,
		}
	}

	args := tc.Arguments

	// Intercept hook: an extension or other guard can refuse the
	// call before any side effect happens, OR rewrite the args
	// seen by the tool. The model sees the reason as the tool
	// error, learns from it, and (typically) proposes a different
	// action; rewrites are invisible to the model (they apply only
	// to the execution).
	if a.BeforeToolExecute != nil {
		allowed, reason, modified := a.BeforeToolExecute(tc)
		if !allowed {
			if reason == "" {
				reason = "tool call refused by extension guard"
			}
			return ToolResult{
				Content: []provider.Content{provider.TextBlock{Text: reason}},
				IsError: true,
			}
		}
		if len(modified) > 0 && json.Valid(modified) {
			args = modified
		}
	}

	if len(args) == 0 {
		args = json.RawMessage("{}")
	}

	// Spend the notice's single summary use only now: a call refused by the
	// intercept hook never reaches the tool, so it must not consume it.
	if summaryCall && !a.takeSummaryCredit() {
		return ToolResult{
			Content: []provider.Content{provider.TextBlock{Text: SummaryGateClosedText}},
			IsError: true,
		}
	}

	// Recover panics so a buggy tool does not crash the agent.
	started := time.Now()
	sink(EvToolExecutionStart{ID: tc.ID, StartedAt: started.UnixMilli(), Name: tc.Name, Args: args})
	var res ToolResult
	func() {
		defer func() {
			if r := recover(); r != nil {
				res = ToolResult{
					Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("panic: %v", r)}},
					IsError: true,
				}
			}
		}()
		out, err := tool.Execute(WithToolCallID(ctx, tc.ID), args, func(text string) {
			sink(EvToolProgress{ID: tc.ID, Text: text})
		})
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				res = ToolResult{
					Content: []provider.Content{provider.TextBlock{Text: "aborted: " + err.Error()}},
					IsError: true,
				}
				return
			}
			if errors.Is(err, context.DeadlineExceeded) {
				res = ToolResult{
					Content: []provider.Content{provider.TextBlock{Text: "timed out: " + err.Error()}},
					IsError: true,
				}
				return
			}
			res = ToolResult{
				Content: []provider.Content{provider.TextBlock{Text: err.Error()}},
				IsError: true,
			}
			return
		}
		res = out
	}()
	res.StartedAt = started.UnixMilli()
	res.DurationMs = time.Since(started).Milliseconds()
	// A failed summary call (bad args, panic) must not waste the notice's
	// single use: hand the credit back so the model can retry. A recorded
	// summary lifts any hold right away, so later calls in the same batch
	// run normally.
	if summaryCall {
		if res.IsError {
			a.restoreSummaryCredit()
		} else {
			a.clearSummaryGate()
		}
	}
	// Single choke point: every result body is pure tool content wrapped in
	// the <tool_result> envelope (type=error only for tool misuse).
	res.Content = WrapToolResultContent(res)
	return res
}

// extractText concatenates all TextBlock content in a message. Used
// by BeforeAssistantMessage so guards see a single string instead of
// having to walk provider.Content themselves.
func mirrorToolImagesAsUser(msg provider.Message) provider.Message {
	var content []provider.Content
	for _, c := range msg.Content {
		tr, ok := c.(provider.ToolResultBlock)
		if !ok {
			continue
		}
		for _, inner := range tr.Content {
			switch v := inner.(type) {
			case provider.TextBlock:
				// Keep short textual context so the model understands why
				// the images appeared, but don't duplicate giant read
				// outputs verbatim.
				if len(v.Text) > 0 && len(v.Text) <= 500 {
					content = append(content, v)
				}
			case provider.ImageBlock:
				content = append(content, v)
			}
		}
	}
	if len(content) == 0 {
		return provider.Message{}
	}
	prefix := provider.TextBlock{Text: "Tool output included the following image content:"}
	content = append([]provider.Content{prefix}, content...)
	return provider.Message{Role: provider.RoleUser, Content: content, Time: time.Now()}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func extractText(msg provider.Message) string {
	var out string
	for _, c := range msg.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			if out != "" {
				out += "\n"
			}
			out += tb.Text
		}
	}
	return out
}

// textCharacterCount ignores whitespace so a blank response still uses the
// empty-response nudge, even when the provider splits it into many deltas.
func textCharacterCount(text string) int {
	count := 0
	for _, r := range text {
		if !unicode.IsSpace(r) {
			count++
		}
	}
	return count
}

// successfulCompletion reports whether the assistant called the turn-ending
// tool and its result succeeded. The accepted name is passed in
// (Agent.CompletionTool) so a rename cannot silently stop ending turns.
func successfulCompletion(names []string, assistant, results provider.Message) bool {
	wanted := map[string]bool{}
	for _, name := range names {
		wanted[name] = true
	}
	ids := map[string]bool{}
	for _, content := range assistant.Content {
		if call, ok := content.(provider.ToolCallBlock); ok && wanted[call.Name] {
			ids[call.ID] = true
		}
	}
	for _, content := range results.Content {
		if result, ok := content.(provider.ToolResultBlock); ok && ids[result.CallID] && !result.IsError {
			return true
		}
	}
	return false
}

// completionNames lists the tool names that end a turn. It is exactly
// Agent.CompletionTool: one name in every mode.
func (a *Agent) completionNames() []string {
	if a.CompletionTool == "" {
		return nil
	}
	return []string{a.CompletionTool}
}

// isCompletionCall reports whether name is the turn-ending tool.
func (a *Agent) isCompletionCall(name string) bool {
	return a.CompletionTool != "" && name == a.CompletionTool
}

func (a *Agent) appendToolMessage(message provider.Message) {
	a.stampTurn(&message)
	a.mu.Lock()
	a.messages = append(a.messages, message)
	a.rev++
	a.mu.Unlock()
	a.fireMessageAppended(message)
}
