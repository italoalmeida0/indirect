package core

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Goal lifecycle phases.
const (
	GoalPhaseClarifying  = "clarifying"
	GoalPhaseActive      = "active"
	GoalPhasePaused      = "paused"
	GoalPhaseBlocked     = "blocked"
	GoalPhaseTimeLimited = "time_limited"
	GoalPhaseComplete    = "complete"
)

// Goal defaults and bounds.
const (
	DefaultMaxGoalJudgeRounds = 40
	DefaultGoalStallThreshold = 3
	MaxGoalProgressNotes      = 40
	MaxGoalJudgeHistory       = 60
)

// ErrGoalRevisionMismatch indicates a CAS conflict on GoalState mutation.
var ErrGoalRevisionMismatch = errors.New("goal revision mismatch")

// GoalJudgeRecord records one completed Goal Judge evaluation round so future
// rounds have full cross-round rebuttal memory and auditability.
type GoalJudgeRecord struct {
	Round        int      `json:"round"`
	At           int64    `json:"at"`
	AgentSummary string   `json:"agentSummary,omitempty"`
	Verdict      string   `json:"verdict"` // "complete" | "continue" | "blocked" | "wait"
	Reason       string   `json:"reason,omitempty"`
	Feedback     string   `json:"feedback,omitempty"`
	MissingItems []string `json:"missingItems,omitempty"`
	CheckedFiles []string `json:"checkedFiles,omitempty"`
}

// Clone returns a deep copy of r.
func (r GoalJudgeRecord) Clone() GoalJudgeRecord {
	cp := r
	if len(r.MissingItems) > 0 {
		cp.MissingItems = append([]string(nil), r.MissingItems...)
	}
	if len(r.CheckedFiles) > 0 {
		cp.CheckedFiles = append([]string(nil), r.CheckedFiles...)
	}
	return cp
}

// GoalState is the durable per-session Goal Mode state persisted on
// SessionRecord.Goal and journaled via walTypeGoal.
type GoalState struct {
	ID                       string            `json:"id"`
	Revision                 int64             `json:"revision"`
	Phase                    string            `json:"phase"` // "clarifying" | "active" | "paused" | "blocked" | "time_limited" | "complete"
	PausedByHuman            bool              `json:"pausedByHuman,omitempty"`
	RawPrompt                string            `json:"rawPrompt,omitempty"`
	Objective                string            `json:"objective,omitempty"`
	CompletionCriteria       []string          `json:"completionCriteria,omitempty"`
	Notes                    string            `json:"notes,omitempty"`
	ProgressNotes            []string          `json:"progressNotes,omitempty"`
	CreatedAt                int64             `json:"createdAt,omitempty"`
	UpdatedAt                int64             `json:"updatedAt,omitempty"`
	TotalDurationMs          int64             `json:"totalDurationMs,omitempty"`
	DeadlineAt               int64             `json:"deadlineAt,omitempty"`
	FiredMilestones          []string          `json:"firedMilestones,omitempty"`
	JudgeRounds              int               `json:"judgeRounds,omitempty"`
	MaxJudgeRounds           int               `json:"maxJudgeRounds,omitempty"`
	StallRounds              int               `json:"stallRounds,omitempty"`
	LastActivityHash         string            `json:"lastActivityHash,omitempty"`
	ConsecutiveBlockAttempts int               `json:"consecutiveBlockAttempts,omitempty"`
	JudgeHistory             []GoalJudgeRecord `json:"judgeHistory,omitempty"`
	WrapUpRequested          bool              `json:"wrapUpRequested,omitempty"`
	LastCompactionRev        int               `json:"lastCompactionRev,omitempty"`
	AppBuilder               bool              `json:"appBuilder,omitempty"`
	PeriodicIntervalMs       int64             `json:"periodicIntervalMs,omitempty"`

	// Internal durable tracking fields for progress-aware stall checks and
	// main-agent tool assertions feeding the Goal Judge.
	LastMissingSignature   string `json:"lastMissingSignature,omitempty"`
	LastJudgeMsgIdx        int    `json:"lastJudgeMsgIdx,omitempty"`
	AgentClaimedComplete   bool   `json:"agentClaimedComplete,omitempty"`
	AgentCompleteSummary   string `json:"agentCompleteSummary,omitempty"`
	AgentBlockedReason     string `json:"agentBlockedReason,omitempty"`
	AgentBlockedNeedsHuman bool   `json:"agentBlockedNeedsHuman,omitempty"`
}

// Clone returns a deep copy of g, or nil if g is nil.
func (g *GoalState) Clone() *GoalState {
	if g == nil {
		return nil
	}
	cp := *g
	if len(g.CompletionCriteria) > 0 {
		cp.CompletionCriteria = append([]string(nil), g.CompletionCriteria...)
	}
	if len(g.ProgressNotes) > 0 {
		cp.ProgressNotes = append([]string(nil), g.ProgressNotes...)
	}
	if len(g.FiredMilestones) > 0 {
		cp.FiredMilestones = append([]string(nil), g.FiredMilestones...)
	}
	if len(g.JudgeHistory) > 0 {
		cp.JudgeHistory = make([]GoalJudgeRecord, len(g.JudgeHistory))
		for i, rec := range g.JudgeHistory {
			cp.JudgeHistory[i] = rec.Clone()
		}
	}
	return &cp
}

// IsActive reports whether g is currently active and not paused by human.
func (g *GoalState) IsActive() bool {
	return g != nil && g.Phase == GoalPhaseActive && !g.PausedByHuman
}

// HasDeadline reports whether g has a bounded deadline.
func (g *GoalState) HasDeadline() bool {
	return g != nil && g.DeadlineAt > 0
}

// RemainingMs returns remaining milliseconds until DeadlineAt (0 if no deadline
// or already expired).
func (g *GoalState) RemainingMs(nowMs int64) int64 {
	if g == nil || g.DeadlineAt <= 0 {
		return 0
	}
	rem := g.DeadlineAt - nowMs
	if rem < 0 {
		return 0
	}
	return rem
}

// RemainingDuration returns the remaining duration until DeadlineAt.
func (g *GoalState) RemainingDuration(now time.Time) time.Duration {
	return time.Duration(g.RemainingMs(now.UnixMilli())) * time.Millisecond
}

// ElapsedMs returns elapsed milliseconds since the active budget started
// (anchored from DeadlineAt - TotalDurationMs for bounded goals so deadline
// extensions reset cleanly), clamped to [0, TotalDurationMs]. For unbounded
// goals, elapsed time is measured from CreatedAt.
func (g *GoalState) ElapsedMs(nowMs int64) int64 {
	if g == nil {
		return 0
	}
	if g.HasDeadline() && g.TotalDurationMs > 0 {
		startedAt := g.DeadlineAt - g.TotalDurationMs
		el := nowMs - startedAt
		if el < 0 {
			return 0
		}
		if el > g.TotalDurationMs {
			return g.TotalDurationMs
		}
		return el
	}
	if g.CreatedAt > 0 && nowMs > g.CreatedAt {
		return nowMs - g.CreatedAt
	}
	return 0
}

// EffectiveMaxJudgeRounds returns MaxJudgeRounds or DefaultMaxGoalJudgeRounds.
func (g *GoalState) EffectiveMaxJudgeRounds() int {
	if g != nil && g.MaxJudgeRounds > 0 {
		return g.MaxJudgeRounds
	}
	return DefaultMaxGoalJudgeRounds
}

// CheckRevision enforces CAS optimistic concurrency when expected > 0.
func (g *GoalState) CheckRevision(expected int64) error {
	if expected <= 0 {
		return nil
	}
	if g == nil || g.Revision != expected {
		return ErrGoalRevisionMismatch
	}
	return nil
}

// BumpRevision advances Revision monotonically and updates UpdatedAt.
func (g *GoalState) BumpRevision(nowMs int64) {
	if g == nil {
		return
	}
	g.Revision++
	if nowMs > 0 {
		g.UpdatedAt = nowMs
	} else {
		g.UpdatedAt = time.Now().UnixMilli()
	}
}

// HasFiredMilestone reports whether key is already recorded in FiredMilestones.
func (g *GoalState) HasFiredMilestone(key string) bool {
	if g == nil || key == "" {
		return false
	}
	for _, k := range g.FiredMilestones {
		if k == key {
			return true
		}
	}
	return false
}

// MarkMilestoneFired appends key if not already present and reports whether it
// was newly added.
func (g *GoalState) MarkMilestoneFired(key string) bool {
	if g == nil || key == "" || g.HasFiredMilestone(key) {
		return false
	}
	g.FiredMilestones = append(g.FiredMilestones, key)
	return true
}

// AppendProgressNote appends a progress checkpoint note capped to MaxGoalProgressNotes.
func (g *GoalState) AppendProgressNote(note string) {
	if g == nil {
		return
	}
	note = strings.TrimSpace(note)
	if note == "" {
		return
	}
	g.ProgressNotes = append(g.ProgressNotes, note)
	if len(g.ProgressNotes) > MaxGoalProgressNotes {
		g.ProgressNotes = append([]string(nil), g.ProgressNotes[len(g.ProgressNotes)-MaxGoalProgressNotes:]...)
	}
}

// AppendJudgeRecord records one judge evaluation capped to MaxGoalJudgeHistory.
func (g *GoalState) AppendJudgeRecord(rec GoalJudgeRecord) {
	if g == nil {
		return
	}
	g.JudgeHistory = append(g.JudgeHistory, rec.Clone())
	if len(g.JudgeHistory) > MaxGoalJudgeHistory {
		g.JudgeHistory = append([]GoalJudgeRecord(nil), g.JudgeHistory[len(g.JudgeHistory)-MaxGoalJudgeHistory:]...)
	}
}

// ---- Duration & Deadline Parsing ----

var goalDurationTokenRe = regexp.MustCompile(`(?i)^(?:\d+(?:\.\d+)?[dhms])+$`)
var goalDurationPartRe = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)([dhms])`)
var goalDateOnlyRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
var goalTimeOnlyRe = regexp.MustCompile(`^\d{2}:\d{2}(?::\d{2})?(?:Z|[+-]\d{2}:?\d{2})?$`)

// ParseGoalDuration parses a relative duration specification supporting days,
// hours, minutes, and seconds (e.g. "30s", "45m", "1h", "1h30m", "2d", "1d12h").
func ParseGoalDuration(spec string) (time.Duration, error) {
	s := strings.TrimSpace(spec)
	if s == "" || !goalDurationTokenRe.MatchString(s) {
		return 0, fmt.Errorf("invalid duration %q (examples: 30s, 45m, 1h, 1h30m, 2d, 1d12h)", spec)
	}
	matches := goalDurationPartRe.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return 0, fmt.Errorf("invalid duration %q", spec)
	}
	seenUnit := map[string]bool{}
	var totalSec float64
	for _, m := range matches {
		val, err := strconv.ParseFloat(m[1], 64)
		if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
			return 0, fmt.Errorf("invalid duration %q", spec)
		}
		unit := strings.ToLower(m[2])
		if seenUnit[unit] {
			return 0, fmt.Errorf("duplicate unit %q in duration %q", unit, spec)
		}
		seenUnit[unit] = true
		switch unit {
		case "d":
			totalSec += val * 86400
		case "h":
			totalSec += val * 3600
		case "m":
			totalSec += val * 60
		case "s":
			totalSec += val
		default:
			return 0, fmt.Errorf("unsupported duration unit %q", unit)
		}
	}
	if totalSec <= 0 {
		return 0, fmt.Errorf("duration %q must be greater than zero", spec)
	}
	// Cap at 365 days to avoid int64 overflow in time.Duration.
	if totalSec > 365*86400 {
		return 0, fmt.Errorf("duration %q exceeds maximum supported window (365d)", spec)
	}
	d := time.Duration(math.Round(totalSec * float64(time.Second)))
	if d <= 0 {
		return 0, fmt.Errorf("duration %q must be greater than zero", spec)
	}
	return d, nil
}

// ParseGoalTimeSpec parses either a relative duration ("30s", "45m", "1h30m",
// "2d", "1d12h") or an absolute ISO / YYYY-MM-DD HH:MM[:SS] deadline relative
// to now. Returns the resolved absolute deadline and total duration.
func ParseGoalTimeSpec(spec string, now time.Time) (deadline time.Time, totalDuration time.Duration, err error) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return time.Time{}, 0, fmt.Errorf("empty time specification")
	}
	if d, derr := ParseGoalDuration(s); derr == nil {
		return now.Add(d), d, nil
	}
	// Try absolute date-time formats.
	utcFormats := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04Z07:00",
		"2006-01-02T15:04Z",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04Z07:00",
		"2006-01-02 15:04:05Z",
		"2006-01-02 15:04Z",
	}
	for _, layout := range utcFormats {
		if t, perr := time.Parse(layout, s); perr == nil {
			dur := t.Sub(now)
			if dur <= 0 {
				return time.Time{}, 0, fmt.Errorf("deadline %q is in the past", spec)
			}
			return t, dur, nil
		}
	}
	// Naive local date-time formats without explicit timezone offset use now.Location().
	localFormats := []string{
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
	}
	loc := now.Location()
	if loc == nil {
		loc = time.UTC
	}
	for _, layout := range localFormats {
		if t, perr := time.ParseInLocation(layout, s, loc); perr == nil {
			dur := t.Sub(now)
			if dur <= 0 {
				return time.Time{}, 0, fmt.Errorf("deadline %q is in the past", spec)
			}
			return t, dur, nil
		}
	}
	return time.Time{}, 0, fmt.Errorf("invalid time specification %q (use duration like 45m, 1h30m, 2d or ISO date-time like 2026-12-19T18:00Z)", spec)
}

// ParsedGoalCommand is the structured result of parsing a `/goal ...` command.
type ParsedGoalCommand struct {
	Action          string // "set" | "pause" | "resume" | "clear" | "status"
	RawPrompt       string
	TimeSpec        string
	HasTimeSpec     bool
	ClearDeadline   bool
	DeadlineAt      int64
	TotalDurationMs int64
}

// ParseGoalCommand parses a `/goal ...` slash command string.
func ParseGoalCommand(raw string, now time.Time) (ParsedGoalCommand, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ParsedGoalCommand{}, fmt.Errorf("empty goal command")
	}
	lower := strings.ToLower(trimmed)
	if lower != "/goal" && !strings.HasPrefix(lower, "/goal ") && !strings.HasPrefix(lower, "/goal\t") && !strings.HasPrefix(lower, "/goal\n") {
		return ParsedGoalCommand{}, fmt.Errorf("not a /goal command")
	}
	rest := strings.TrimSpace(trimmed[len("/goal"):])
	if rest == "" {
		return ParsedGoalCommand{Action: "status"}, nil
	}

	// Single-word subcommands (no extra arguments).
	fields := strings.Fields(rest)
	if len(fields) == 1 {
		switch strings.ToLower(fields[0]) {
		case "pause":
			return ParsedGoalCommand{Action: "pause"}, nil
		case "resume":
			return ParsedGoalCommand{Action: "resume"}, nil
		case "clear":
			return ParsedGoalCommand{Action: "clear"}, nil
		case "status":
			return ParsedGoalCommand{Action: "status"}, nil
		}
	}

	out := ParsedGoalCommand{Action: "set"}
	cur := rest

	// Helper to peel the next whitespace-delimited token (preserving quoted values
	// for --time / --until-time) along with the untouched remainder string so the
	// user's raw prompt keeps its exact formatting and newlines.
	peelToken := func(s string) (tok string, tail string) {
		s = strings.TrimLeft(s, " \t\r\n")
		if s == "" {
			return "", ""
		}
		if s[0] == '"' || s[0] == '\'' {
			q := s[0]
			if end := strings.IndexByte(s[1:], q); end >= 0 {
				return s[1 : 1+end], strings.TrimLeft(s[2+end:], " \t")
			}
		}
		idx := strings.IndexAny(s, " \t\r\n")
		if idx < 0 {
			return s, ""
		}
		return s[:idx], strings.TrimLeft(s[idx:], " \t")
	}

	firstTok, afterFirst := peelToken(cur)
	firstLower := strings.ToLower(firstTok)

	// Explicit --time / --until-time flags (supports --flag=val, --flag val, and
	// two-token YYYY-MM-DD HH:MM[:SS] after --until-time / --time).
	isTimeFlag := firstLower == "--time" || firstLower == "--until-time" ||
		strings.HasPrefix(firstLower, "--time=") || strings.HasPrefix(firstLower, "--until-time=")
	if isTimeFlag {
		var spec string
		if eq := strings.IndexByte(firstTok, '='); eq >= 0 {
			spec = strings.Trim(firstTok[eq+1:], `"'`)
			cur = strings.TrimSpace(afterFirst)
		} else {
			var nextTok string
			nextTok, cur = peelToken(afterFirst)
			spec = nextTok
			// Check for two-token date + time ("2026-12-19 18:00").
			if goalDateOnlyRe.MatchString(spec) {
				maybeTime, afterTime := peelToken(cur)
				if goalTimeOnlyRe.MatchString(maybeTime) {
					spec = spec + " " + maybeTime
					cur = afterTime
				}
			}
			cur = strings.TrimSpace(cur)
		}
		specLower := strings.ToLower(strings.TrimSpace(spec))
		if specLower == "none" || specLower == "unlimited" || specLower == "off" || specLower == "clear" {
			out.HasTimeSpec = true
			out.ClearDeadline = true
			out.TimeSpec = specLower
		} else {
			if spec == "" {
				return ParsedGoalCommand{}, fmt.Errorf("%s requires a duration or date-time value", firstTok)
			}
			deadline, dur, err := ParseGoalTimeSpec(spec, now)
			if err != nil {
				return ParsedGoalCommand{}, err
			}
			out.HasTimeSpec = true
			out.TimeSpec = spec
			out.DeadlineAt = deadline.UnixMilli()
			out.TotalDurationMs = dur.Milliseconds()
		}
		out.RawPrompt = strings.TrimSpace(cur)
		return out, nil
	}

	// Natural leading shorthand:
	//   - `/goal 1h <prompt>`, `/goal 45m <prompt>`, `/goal 2d <prompt>`, `/goal 1h30m <prompt>`
	//   - `/goal 2026-12-19T18:00Z <prompt>`
	//   - `/goal 2026-12-19 18:00 <prompt>`
	if goalDateOnlyRe.MatchString(firstTok) {
		maybeTime, afterTime := peelToken(afterFirst)
		if goalTimeOnlyRe.MatchString(maybeTime) {
			combined := firstTok + " " + maybeTime
			deadline, dur, err := ParseGoalTimeSpec(combined, now)
			if err != nil {
				return ParsedGoalCommand{}, err
			}
			out.HasTimeSpec = true
			out.TimeSpec = combined
			out.DeadlineAt = deadline.UnixMilli()
			out.TotalDurationMs = dur.Milliseconds()
			out.RawPrompt = strings.TrimSpace(afterTime)
			return out, nil
		}
	}
	if looksLikeLeadingTimeToken(firstTok) {
		deadline, dur, err := ParseGoalTimeSpec(firstTok, now)
		if err != nil {
			return ParsedGoalCommand{}, err
		}
		out.HasTimeSpec = true
		out.TimeSpec = firstTok
		out.DeadlineAt = deadline.UnixMilli()
		out.TotalDurationMs = dur.Milliseconds()
		out.RawPrompt = strings.TrimSpace(afterFirst)
		return out, nil
	}

	out.RawPrompt = strings.TrimSpace(cur)
	return out, nil
}

func looksLikeLeadingTimeToken(tok string) bool {
	if tok == "" {
		return false
	}
	if goalDurationTokenRe.MatchString(tok) {
		return true
	}
	// ISO date-time with T separator (e.g. 2026-12-19T18:00Z or 2026-12-19T18:00:00-03:00).
	if len(tok) >= 16 && tok[4] == '-' && tok[7] == '-' && (tok[10] == 'T' || tok[10] == 't') {
		return true
	}
	return false
}

// ---- Proportional Milestone Scheduler ----

// GoalMilestone describes one proportional time-remaining reminder for a
// bounded Goal.
type GoalMilestone struct {
	Key         string
	RemainingMs int64
	FireAt      int64
	Urgent      bool // true -> actively wakes parked Swarm coordinator
	Guidance    string
}

const (
	goalFinal2mThresholdMs = int64(15 * time.Minute / time.Millisecond)
	goalFinal2mRemainingMs = int64(2 * time.Minute / time.Millisecond)
	goalFinal2mGuardGapMs  = int64(30 * time.Second / time.Millisecond)
)

// ComputeGoalMilestones builds the deduplicated, spam-free, chronologically
// ordered list of proportional time-remaining reminders for a bounded goal.
//
// Proportional ladder: 50%, 25%, 15%, 10%, 5%, 2% (and final2m for durations
// >= 15m). When totalDurationMs >= 15m, proportional milestones closer than
// 2m30s to the deadline are absorbed by final2m (2m remaining) so reminders
// stay strictly monotonic and never double-fire seconds apart.
func ComputeGoalMilestones(deadlineAt, totalDurationMs int64) []GoalMilestone {
	if deadlineAt <= 0 || totalDurationMs <= 0 {
		return nil
	}
	type spec struct {
		key      string
		pct      int64
		urgent   bool
		guidance string
	}
	specs := []spec{
		{
			key:      "50%",
			pct:      50,
			urgent:   false,
			guidance: "Halfway through the time budget. Check progress against every completion criterion and keep momentum focused on core deliverables.",
		},
		{
			key:      "25%",
			pct:      25,
			urgent:   false,
			guidance: "Quarter of the time budget remaining. Prioritize unfinished core criteria and avoid low-value detours.",
		},
		{
			key:      "15%",
			pct:      15,
			urgent:   true,
			guidance: "Tightening window — prioritize core completion and verification; guide any active subagents or Swarm workers to converge now.",
		},
		{
			key:      "10%",
			pct:      10,
			urgent:   false,
			guidance: "Stop adding new scope — stabilize current work, resolve remaining defects, and run verification.",
		},
		{
			key:      "5%",
			pct:      5,
			urgent:   true,
			guidance: "Final wrap-up window — finish verification, integrate any worker outputs, and prepare your final delivery.",
		},
		{
			key:      "2%",
			pct:      2,
			urgent:   true,
			guidance: "Final countdown — wrap up immediately, verify critical checks, and deliver your verified result before deadline expiration.",
		},
	}

	useFinal2m := totalDurationMs >= goalFinal2mThresholdMs
	minRemMs := int64(10 * time.Second / time.Millisecond)
	if useFinal2m {
		minRemMs = goalFinal2mRemainingMs + goalFinal2mGuardGapMs
	}
	minGapMs := totalDurationMs / 25
	if minGapMs < int64(15*time.Second/time.Millisecond) {
		minGapMs = int64(15 * time.Second / time.Millisecond)
	}
	if minGapMs > int64(60*time.Second/time.Millisecond) {
		minGapMs = int64(60 * time.Second / time.Millisecond)
	}

	var out []GoalMilestone
	for _, s := range specs {
		rem := (totalDurationMs * s.pct) / 100
		if rem < minRemMs || rem >= totalDurationMs {
			continue
		}
		fireAt := deadlineAt - rem
		if len(out) > 0 && fireAt-out[len(out)-1].FireAt < minGapMs {
			continue
		}
		out = append(out, GoalMilestone{
			Key:         s.key,
			RemainingMs: rem,
			FireAt:      fireAt,
			Urgent:      s.urgent,
			Guidance:    s.guidance,
		})
	}
	if useFinal2m {
		out = append(out, GoalMilestone{
			Key:         "final2m",
			RemainingMs: goalFinal2mRemainingMs,
			FireAt:      deadlineAt - goalFinal2mRemainingMs,
			Urgent:      true,
			Guidance:    "Final 2-minute countdown — stop new work, land/verify what is ready, and deliver your final summary immediately.",
		})
	}
	return out
}

// ComputeAppBuilderGoalMilestones builds the periodic elapsed-time check-in
// schedule and wrap-up milestones for timed App Builder goals, returning both
// the strictly monotonic chronological milestones and the chosen periodic
// interval in milliseconds.
//
// Periodic cadence:
//   - <= 15m: every 3m (plus 4m wrap-up for >= 12m, 2m urgent check, and 1m final warning)
//   - 16m – 40m: every 5m (plus min(5m, 20%) wrap-up, 2m urgent check, and 1m final warning)
//   - > 40m: every max(8m, ceil_min(total/12)) (plus 15% wrap-up, 3m final
//     wrap-up, and 1m final countdown)
func ComputeAppBuilderGoalMilestones(startedAt, deadlineAt, totalDurationMs int64) ([]GoalMilestone, int64) {
	if deadlineAt <= 0 || totalDurationMs <= 0 {
		return nil, 0
	}
	if startedAt <= 0 || startedAt >= deadlineAt {
		startedAt = deadlineAt - totalDurationMs
	}

	const (
		secMs = int64(time.Second / time.Millisecond)
		minMs = int64(time.Minute / time.Millisecond)
	)

	var intervalMs int64
	switch {
	case totalDurationMs <= 15*minMs:
		intervalMs = 3 * minMs
	case totalDurationMs <= 40*minMs:
		intervalMs = 5 * minMs
	default:
		intervalMs = 8 * minMs
		scaled := totalDurationMs / 12
		if scaled > intervalMs {
			// Round up to whole minutes so tick keys stay clean (e.g. tick_15m, tick_20m).
			rounded := ((scaled + minMs - 1) / minMs) * minMs
			if rounded > intervalMs {
				intervalMs = rounded
			}
		}
	}

	var wrapUpRemMs int64
	switch {
	case totalDurationMs > 40*minMs:
		wrapUpRemMs = (totalDurationMs * 15) / 100
	case totalDurationMs > 15*minMs:
		wrapUpRemMs = 5 * minMs
		if p20 := (totalDurationMs * 20) / 100; p20 < wrapUpRemMs {
			wrapUpRemMs = p20
		}
	case totalDurationMs >= 12*minMs:
		// 15m budgets need ~4m of wrap-up headroom so a large model step +
		// app_frontend_lint + inspect_images + app_deploy always land cleanly.
		wrapUpRemMs = 4 * minMs
	case totalDurationMs >= 8*minMs:
		wrapUpRemMs = 2*minMs + 30*secMs
	default:
		wrapUpRemMs = (totalDurationMs * 25) / 100
		if wrapUpRemMs < 30*secMs && totalDurationMs >= 60*secMs {
			wrapUpRemMs = 30 * secMs
		}
		if wrapUpRemMs < 10*secMs {
			wrapUpRemMs = 0
		}
	}
	if wrapUpRemMs >= totalDurationMs {
		wrapUpRemMs = 0
	}

	const tickGuardGapMs = 45 * secMs
	limitFireAt := deadlineAt - tickGuardGapMs
	wrapUpFireAt := int64(0)
	if wrapUpRemMs > 0 {
		wrapUpFireAt = deadlineAt - wrapUpRemMs
		if wrapUpFireAt-tickGuardGapMs < limitFireAt {
			limitFireAt = wrapUpFireAt - tickGuardGapMs
		}
	}

	totalLabel := FormatGoalRemaining(totalDurationMs)
	intervalLabel := FormatGoalRemaining(intervalMs)

	var out []GoalMilestone
	if intervalMs > 0 {
		for elapsed := intervalMs; elapsed < totalDurationMs; elapsed += intervalMs {
			fireAt := startedAt + elapsed
			if fireAt > limitFireAt || fireAt >= deadlineAt {
				break
			}
			rem := deadlineAt - fireAt
			elapsedPct := (elapsed * 100) / totalDurationMs
			var guidance string
			switch {
			case elapsedPct < 35:
				guidance = fmt.Sprintf(
					"You still have abundant time left in your %s budget. Do NOT rush or ship a bare-bones prototype — build cleanly in focused modules and aim to land a playable, verified (app_backend_test + app_frontend_lint + inspect_images) and deployed (app_deploy) V1 by ~45%% elapsed, leaving the second half to deepen features and polish. Automatic time updates will keep arriving every %s.",
					totalLabel, intervalLabel,
				)
			case elapsedPct < 65:
				guidance = fmt.Sprintf(
					"Mid-budget check-in (%s budget, abundant time remaining): if you have NOT deployed a working V1 yet, finish a complete playable vertical slice, run app_backend_test + app_frontend_lint, visually inspect _preview/latest.png with inspect_images, and call app_deploy NOW so a live verified build is online. If V1 is already live, keep expanding depth, content, interactivity, and visual craft. Automatic time updates will keep arriving every %s.",
					totalLabel, intervalLabel,
				)
			case elapsedPct < 85:
				guidance = "Core systems should be live and converging now. Deepen polish based on inspect_images reviews of _preview/*.png, run interactive end-to-end tests via app_frontend_lint and app_backend_test, fix rough edges, and call app_deploy after each verified upgrade."
			default:
				guidance = "Entering wrap-up — stop starting large new files or risky features, finish styling/polish, run final app_backend_test + app_frontend_lint + inspect_images, call app_deploy, verify the live build cleanly, and call finish_entire_request before the deadline."
			}
			out = append(out, GoalMilestone{
				Key:         "tick_" + FormatGoalElapsed(elapsed),
				RemainingMs: rem,
				FireAt:      fireAt,
				Urgent:      elapsedPct >= 85,
				Guidance:    guidance,
			})
		}
	}

	if wrapUpRemMs > 0 && wrapUpFireAt > startedAt && wrapUpFireAt < deadlineAt {
		out = append(out, GoalMilestone{
			Key:         "app_wrap_up",
			RemainingMs: wrapUpRemMs,
			FireAt:      wrapUpFireAt,
			Urgent:      true,
			Guidance:    "Wrap-up window — stop starting large new files or risky features. Finish styling and integration, run final app_backend_test + app_frontend_lint, visually inspect _preview/latest.png with inspect_images, call app_deploy so the live build is up to date, and conclude via goal(complete) + finish_entire_request before the deadline.",
		})
	}

	// For budgets > 40m where app_wrap_up fires at 15% remaining (> 6m), add a
	// dedicated final 3-minute reminder so the builder gets a crisp final push.
	if totalDurationMs > 40*minMs && wrapUpRemMs > 3*minMs+tickGuardGapMs {
		rem3m := 3 * minMs
		fire3m := deadlineAt - rem3m
		if len(out) == 0 || fire3m > out[len(out)-1].FireAt {
			out = append(out, GoalMilestone{
				Key:         "app_final_3m",
				RemainingMs: rem3m,
				FireAt:      fire3m,
				Urgent:      true,
				Guidance:    "Final 3 minutes — stop adding new features, finalize app_backend_test and app_frontend_lint, call app_deploy to verify the live build, and prepare to call finish_entire_request cleanly.",
			})
		}
	}

	// For 12m–40m budgets where wrap-up started at 4m–5m remaining, add an urgent
	// 2-minute deploy check so undeployed edits never get caught by the hard deadline.
	if totalDurationMs >= 12*minMs && totalDurationMs <= 40*minMs && wrapUpRemMs >= 3*minMs+30*secMs {
		rem2m := 2 * minMs
		fire2m := deadlineAt - rem2m
		if len(out) == 0 || fire2m > out[len(out)-1].FireAt+30*secMs {
			out = append(out, GoalMilestone{
				Key:         "app_final_2m",
				RemainingMs: rem2m,
				FireAt:      fire2m,
				Urgent:      true,
				Guidance:    "Final 2 minutes — do NOT write big new files. If any changes are undeployed, run app_frontend_lint and app_deploy IMMEDIATELY so the user receives a live working app, then conclude cleanly via finish_entire_request.",
			})
		}
	}

	if totalDurationMs >= 10*minMs {
		rem1m := 1 * minMs
		fire1m := deadlineAt - rem1m
		if len(out) == 0 || fire1m > out[len(out)-1].FireAt+30*secMs {
			out = append(out, GoalMilestone{
				Key:         "app_final_1m",
				RemainingMs: rem1m,
				FireAt:      fire1m,
				Urgent:      true,
				Guidance:    "Final 1-minute countdown — do not start risky refactors. Run app_deploy immediately if any source edits are undeployed, verify the live build, and call finish_entire_request before the deadline expires.",
			})
		}
	}

	return out, intervalMs
}

func goalMilestonesForState(g *GoalState) []GoalMilestone {
	if g == nil || !g.HasDeadline() || g.TotalDurationMs <= 0 {
		return nil
	}
	if g.AppBuilder {
		startedAt := g.DeadlineAt - g.TotalDurationMs
		ms, _ := ComputeAppBuilderGoalMilestones(startedAt, g.DeadlineAt, g.TotalDurationMs)
		return ms
	}
	return ComputeGoalMilestones(g.DeadlineAt, g.TotalDurationMs)
}

// NextPendingGoalMilestone returns the earliest unfired milestone in chronological
// order, or (_, false) if none remain.
func NextPendingGoalMilestone(g *GoalState) (GoalMilestone, bool) {
	if g == nil || !g.HasDeadline() || g.TotalDurationMs <= 0 {
		return GoalMilestone{}, false
	}
	for _, ms := range goalMilestonesForState(g) {
		if !g.HasFiredMilestone(ms.Key) {
			return ms, true
		}
	}
	return GoalMilestone{}, false
}

// CollectDueGoalMilestones returns all unfired milestones whose FireAt <= nowMs
// in chronological order. Callers should mark all returned keys as fired and
// emit ONLY the last (most recent/urgent) milestone to prevent burst spam.
func CollectDueGoalMilestones(g *GoalState, nowMs int64) []GoalMilestone {
	if g == nil || !g.HasDeadline() || g.TotalDurationMs <= 0 {
		return nil
	}
	var due []GoalMilestone
	for _, ms := range goalMilestonesForState(g) {
		if g.HasFiredMilestone(ms.Key) {
			continue
		}
		if ms.FireAt <= nowMs {
			due = append(due, ms)
		}
	}
	return due
}

// FormatGoalElapsed renders a human-friendly compact elapsed duration.
func FormatGoalElapsed(ms int64) string {
	return FormatGoalRemaining(ms)
}

// FormatGoalRemaining renders a human-friendly compact remaining duration.
func FormatGoalRemaining(ms int64) string {
	if ms <= 0 {
		return "0s"
	}
	sec := (ms + 500) / 1000
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	days := sec / 86400
	sec %= 86400
	hours := sec / 3600
	sec %= 3600
	mins := sec / 60
	sec %= 60
	var parts []string
	if days > 0 {
		parts = append(parts, fmt.Sprintf("%dd", days))
	}
	if hours > 0 {
		parts = append(parts, fmt.Sprintf("%dh", hours))
	}
	if mins > 0 {
		parts = append(parts, fmt.Sprintf("%dm", mins))
	}
	if len(parts) == 0 || (days == 0 && hours == 0 && mins < 5 && sec > 0) {
		parts = append(parts, fmt.Sprintf("%ds", sec))
	}
	return strings.Join(parts, "")
}

// ---- Model-Facing Goal Reminders & Formatting ----

func writeGoalCriteriaLines(b *strings.Builder, criteria []string) {
	if len(criteria) == 0 {
		return
	}
	b.WriteString("Completion criteria:\n")
	for i, c := range criteria {
		fmt.Fprintf(b, "%d. %s\n", i+1, strings.TrimSpace(c))
	}
}

func writeGoalProgressLines(b *strings.Builder, notes []string) {
	if len(notes) == 0 {
		return
	}
	b.WriteString("Recorded progress checkpoints:\n")
	for _, n := range notes {
		fmt.Fprintf(b, "- %s\n", strings.TrimSpace(n))
	}
}

func formatDeadlineLine(g *GoalState, now time.Time) string {
	if g == nil || !g.HasDeadline() {
		return "Deadline: none (unlimited — work until all completion criteria are verified)."
	}
	dl := time.UnixMilli(g.DeadlineAt).UTC().Format(time.RFC3339)
	rem := FormatGoalRemaining(g.RemainingMs(now.UnixMilli()))
	total := FormatGoalRemaining(g.TotalDurationMs)
	return fmt.Sprintf("Deadline: %s (remaining: %s, total budget: %s).", dl, rem, total)
}

// FormatGoalActivationReminder builds the initial <system-reminder> injected on
// the root agent's opening Goal turn (never sent to subagents or Swarm workers).
func FormatGoalActivationReminder(g *GoalState, now time.Time, clarifications string) string {
	if g == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("<system-reminder>\n")
	b.WriteString("[Goal Mode Active]\n")
	fmt.Fprintf(&b, "Objective: %s\n", strings.TrimSpace(g.Objective))
	writeGoalCriteriaLines(&b, g.CompletionCriteria)
	if strings.TrimSpace(g.Notes) != "" {
		fmt.Fprintf(&b, "Notes: %s\n", strings.TrimSpace(g.Notes))
	}
	if strings.TrimSpace(clarifications) != "" {
		fmt.Fprintf(&b, "User clarifications:\n%s\n", strings.TrimSpace(clarifications))
	}
	b.WriteString(formatDeadlineLine(g, now))
	b.WriteByte('\n')
	if g.HasDeadline() {
		b.WriteString("Pacing notice: Proportional time-remaining reminders will arrive automatically as the deadline approaches. Subagents and Swarm workers do NOT receive deadline reminders — you are responsible for pacing work and guiding them to finish on time.\n")
	}
	b.WriteString("Execution contract: Use the `goal` tool (`get`, `progress`, `complete`, `blocked`) to record major milestones and assert completion when every criterion is verified. An independent Goal Judge verifies completion at turn end before marking the goal complete.\n")
	b.WriteString("</system-reminder>")
	return b.String()
}

// FormatGoalUpdatedReminder builds the append-only <goal-updated> steer message
// injected when the user live-edits an active/paused goal with `/goal ...`.
func FormatGoalUpdatedReminder(g *GoalState, now time.Time, userUpdate string) string {
	if g == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("<system-reminder>\n<goal-updated>\n")
	fmt.Fprintf(&b, "Objective: %s\n", strings.TrimSpace(g.Objective))
	writeGoalCriteriaLines(&b, g.CompletionCriteria)
	if strings.TrimSpace(g.Notes) != "" {
		fmt.Fprintf(&b, "Notes: %s\n", strings.TrimSpace(g.Notes))
	}
	b.WriteString(formatDeadlineLine(g, now))
	b.WriteByte('\n')
	if strings.TrimSpace(userUpdate) != "" {
		fmt.Fprintf(&b, "User update text: %s\n", strings.TrimSpace(userUpdate))
	}
	if g.AppBuilder {
		b.WriteString("Adjust your app plan and implementation immediately to match the updated goal.\n")
	} else {
		b.WriteString("Adjust your plan and any active subagents/Swarm workers immediately to match the updated goal.\n")
	}
	b.WriteString("</goal-updated>\n</system-reminder>")
	return b.String()
}

// FormatAppBuilderGoalActivationReminder builds the initial <system-reminder>
// injected on an App Builder session's opening timed/untimed Goal turn.
// Deliberately omits subagent/Swarm text and emphasizes full-budget quality
// craft plus automatic periodic elapsed/remaining time check-ins.
func FormatAppBuilderGoalActivationReminder(g *GoalState, now time.Time, clarifySummary string, intervalMs int64) string {
	if g == nil {
		return ""
	}
	nowMs := now.UnixMilli()
	effectiveInterval := intervalMs
	if effectiveInterval <= 0 {
		effectiveInterval = g.PeriodicIntervalMs
	}
	if effectiveInterval <= 0 && g.HasDeadline() && g.TotalDurationMs > 0 {
		_, effectiveInterval = ComputeAppBuilderGoalMilestones(g.DeadlineAt-g.TotalDurationMs, g.DeadlineAt, g.TotalDurationMs)
	}

	var b strings.Builder
	b.WriteString("<system-reminder>\n")
	if g.HasDeadline() && g.TotalDurationMs > 0 {
		b.WriteString("[App Builder Timed Goal Active]\n")
	} else {
		b.WriteString("[App Builder Goal Active]\n")
	}
	fmt.Fprintf(&b, "Objective: %s\n", strings.TrimSpace(g.Objective))
	writeGoalCriteriaLines(&b, g.CompletionCriteria)
	if strings.TrimSpace(g.Notes) != "" {
		fmt.Fprintf(&b, "Notes: %s\n", strings.TrimSpace(g.Notes))
	}
	if strings.TrimSpace(clarifySummary) != "" {
		fmt.Fprintf(&b, "User clarifications:\n%s\n", strings.TrimSpace(clarifySummary))
	}
	if g.HasDeadline() && g.TotalDurationMs > 0 {
		totalStr := FormatGoalRemaining(g.TotalDurationMs)
		remStr := FormatGoalRemaining(g.RemainingMs(nowMs))
		dlStr := time.UnixMilli(g.DeadlineAt).UTC().Format(time.RFC3339)
		fmt.Fprintf(&b, "Time budget: %s (remaining: %s, deadline: %s).\n", totalStr, remStr, dlStr)
		if effectiveInterval > 0 {
			fmt.Fprintf(&b, "Automatic time updates: The harness will automatically inform you of elapsed and remaining time every %s — do NOT guess elapsed time or panic.\n", FormatGoalRemaining(effectiveInterval))
		}
		fmt.Fprintf(&b, "Full-Budget Quality Mandate & Vertical-Slice Rhythm: The user specifically allocated this full %s time budget to get an extraordinary, deep, complete, zero-shortcut app — NOT a stripped-down prototype finished in 3-5 minutes, AND NOT an undeployed pile of code that runs out of time before launching. Never use the timer as an excuse to deliver inferior quality. Keep each source file concise and modular (~150-350 lines per write; batch small modules in parallel — NEVER stall writing a single 1000+ line monolith) and follow a strict 3-phase iterative rhythm:\n1. First ~35-40%% of the budget: Land a complete, playable, tested (app_backend_test + app_frontend_lint), visually inspected (inspect_images on _preview/latest.png), and LIVE deployed (app_deploy) V1 BEFORE midpoint.\n2. Middle ~40-75%% of the budget: Use the remaining budget iteratively to elevate V1 into something extraordinary — expand zones/systems/content/audio/polish, capture named post-interaction screenshots via app_frontend_lint, inspect them visually with inspect_images, fix every visual/functional rough edge, and re-deploy (app_deploy) after each verified upgrade.\n3. Final wrap-up window (~25%% remaining): Stop risky refactors, run final verification + inspect_images + app_deploy, then conclude cleanly.\n", totalStr)
	} else {
		b.WriteString("Time budget: unlimited — work iteratively until every completion criterion is deeply built, verified, and deployed cleanly.\n")
	}
	b.WriteString("Execution contract: Use the `goal` tool (`get`, `progress`, `complete`, `blocked`) to record major milestones and assert completion only after all tests pass and `app_deploy` succeeds cleanly. An independent Goal Judge inspects your app files and verifies quality and deployment before marking the goal complete.\n")
	b.WriteString("</system-reminder>")
	return b.String()
}

// FormatAppBuilderGoalMilestoneReminder builds the append-only periodic
// elapsed/remaining check-in reminder for an App Builder timed goal.
func FormatAppBuilderGoalMilestoneReminder(g *GoalState, ms GoalMilestone, now time.Time) string {
	if g == nil {
		return ""
	}
	nowMs := now.UnixMilli()
	elapsedMs := g.ElapsedMs(nowMs)
	remMs := g.RemainingMs(nowMs)
	pct := 0
	if g.TotalDurationMs > 0 {
		pct = int((elapsedMs * 100) / g.TotalDurationMs)
		if pct < 0 {
			pct = 0
		}
		if pct > 100 {
			pct = 100
		}
	}
	intervalMs := g.PeriodicIntervalMs
	if intervalMs <= 0 && g.HasDeadline() && g.TotalDurationMs > 0 {
		_, intervalMs = ComputeAppBuilderGoalMilestones(g.DeadlineAt-g.TotalDurationMs, g.DeadlineAt, g.TotalDurationMs)
	}
	dl := time.UnixMilli(g.DeadlineAt).UTC().Format(time.RFC3339)

	var b strings.Builder
	b.WriteString("<system-reminder>\n")
	fmt.Fprintf(&b, "[App Builder Time Check — %s]\n", ms.Key)
	fmt.Fprintf(&b, "Elapsed: %s / %s (%d%% used)\n", FormatGoalElapsed(elapsedMs), FormatGoalRemaining(g.TotalDurationMs), pct)
	fmt.Fprintf(&b, "Remaining: %s (deadline: %s)\n", FormatGoalRemaining(remMs), dl)
	if !ms.Urgent && intervalMs > 0 && remMs > intervalMs {
		fmt.Fprintf(&b, "Next automatic time check in ~%s.\n", FormatGoalRemaining(intervalMs))
	}
	fmt.Fprintf(&b, "Guidance: %s\n", ms.Guidance)
	fmt.Fprintf(&b, "Objective: %s\n", strings.TrimSpace(g.Objective))
	b.WriteString("</system-reminder>")
	return b.String()
}

// FormatAppBuilderGoalWrapUpDirective builds the mandatory wrap-up directive
// delivered when an App Builder timed goal's hard deadline expires.
func FormatAppBuilderGoalWrapUpDirective(g *GoalState, now time.Time) string {
	var b strings.Builder
	b.WriteString("<system-reminder>\n")
	b.WriteString("[APP BUILDER GOAL DEADLINE EXPIRED — MANDATORY FINAL WRAP-UP]\n")
	if g != nil {
		fmt.Fprintf(&b, "Objective: %s\n", strings.TrimSpace(g.Objective))
		if g.DeadlineAt > 0 {
			fmt.Fprintf(&b, "Deadline reached at: %s (now: %s).\n",
				time.UnixMilli(g.DeadlineAt).UTC().Format(time.RFC3339),
				now.UTC().Format(time.RFC3339))
		}
	}
	b.WriteString("Do NOT start any new edits, refactors, or risky changes.\n")
	b.WriteString("If verified files are ready on disk and not yet deployed, you may make ONE quick app_deploy({}) call right now so the user receives a live working app — do NOT write or refactor code.\n")
	b.WriteString("Then immediately produce a concise, honest, warm plain-language status report for the user via finish_entire_request (zero internal technical jargon) covering:\n")
	b.WriteString("1. What IS built, verified, and live in the app right now.\n")
	b.WriteString("2. What could not be finished before the time budget ended.\n")
	b.WriteString("3. Recommended next steps if the user wants to run another timed build pass.\n")
	b.WriteString("</system-reminder>")
	return b.String()
}

// FormatGoalMilestoneReminder builds the append-only proportional time-remaining
// reminder for the root agent.
func FormatGoalMilestoneReminder(g *GoalState, ms GoalMilestone, now time.Time) string {
	if g == nil {
		return ""
	}
	rem := FormatGoalRemaining(g.RemainingMs(now.UnixMilli()))
	dl := time.UnixMilli(g.DeadlineAt).UTC().Format(time.RFC3339)
	var b strings.Builder
	b.WriteString("<system-reminder>\n")
	fmt.Fprintf(&b, "[Goal Time Reminder — %s]\n", ms.Key)
	fmt.Fprintf(&b, "Remaining time: %s (deadline: %s).\n", rem, dl)
	fmt.Fprintf(&b, "Guidance: %s\n", ms.Guidance)
	fmt.Fprintf(&b, "Objective: %s\n", strings.TrimSpace(g.Objective))
	b.WriteString("Subagents and Swarm workers do not receive deadline reminders; steer or wrap them up so deliverables land before the deadline.\n")
	b.WriteString("</system-reminder>")
	return b.String()
}

// FormatGoalPostCompactionReminder builds the 1-shot append-only re-anchor
// injected immediately after a compaction commit while a goal is active.
func FormatGoalPostCompactionReminder(g *GoalState, now time.Time) string {
	if g == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("<system-reminder>\n")
	b.WriteString("[Goal Re-Anchor After Context Compaction]\n")
	fmt.Fprintf(&b, "Objective: %s\n", strings.TrimSpace(g.Objective))
	writeGoalCriteriaLines(&b, g.CompletionCriteria)
	if strings.TrimSpace(g.Notes) != "" {
		fmt.Fprintf(&b, "Notes: %s\n", strings.TrimSpace(g.Notes))
	}
	writeGoalProgressLines(&b, g.ProgressNotes)
	if g.HasDeadline() {
		if g.AppBuilder && g.TotalDurationMs > 0 {
			nowMs := now.UnixMilli()
			elapsedMs := g.ElapsedMs(nowMs)
			remMs := g.RemainingMs(nowMs)
			pct := int((elapsedMs * 100) / g.TotalDurationMs)
			if pct < 0 {
				pct = 0
			}
			if pct > 100 {
				pct = 100
			}
			fmt.Fprintf(&b, "Elapsed: %s / %s (%d%% used) | Remaining: %s (deadline: %s).\n",
				FormatGoalElapsed(elapsedMs),
				FormatGoalRemaining(g.TotalDurationMs),
				pct,
				FormatGoalRemaining(remMs),
				time.UnixMilli(g.DeadlineAt).UTC().Format(time.RFC3339),
			)
		} else {
			b.WriteString(formatDeadlineLine(g, now))
			b.WriteByte('\n')
		}
	}
	b.WriteString("</system-reminder>")
	return b.String()
}

// FormatGoalWrapUpDirective builds the mandatory wrap-up directive delivered to
// the main agent when the hard deadline expires.
func FormatGoalWrapUpDirective(g *GoalState, now time.Time) string {
	var b strings.Builder
	b.WriteString("<system-reminder>\n")
	b.WriteString("[GOAL DEADLINE EXPIRED — MANDATORY FINAL WRAP-UP]\n")
	if g != nil {
		fmt.Fprintf(&b, "Objective: %s\n", strings.TrimSpace(g.Objective))
		if g.DeadlineAt > 0 {
			fmt.Fprintf(&b, "Deadline reached at: %s (now: %s).\n",
				time.UnixMilli(g.DeadlineAt).UTC().Format(time.RFC3339),
				now.UTC().Format(time.RFC3339))
		}
	}
	b.WriteString("All active subagents and Swarm workers have been stopped cleanly (their completed code, commits, and isolated workspaces have been preserved).\n")
	b.WriteString("Do NOT start any new edits, builds, tests, or subagent/worker spawns.\n")
	b.WriteString("Immediately produce a concise, honest final status report for the user (via finish_entire_request or your final reply) covering:\n")
	b.WriteString("1. Why the goal was not completed before the deadline.\n")
	b.WriteString("2. What IS completed and verified (including any preserved worker workspaces/branches).\n")
	b.WriteString("3. Exact remaining work and recommended next steps.\n")
	b.WriteString("</system-reminder>")
	return b.String()
}

// FormatGoalJudgeFeedback builds the continuation turn prompt delivered to the
// main agent when the Goal Judge returns verdict="continue".
func FormatGoalJudgeFeedback(g *GoalState, rec GoalJudgeRecord) string {
	var b strings.Builder
	b.WriteString("<system-reminder>\n")
	fmt.Fprintf(&b, "<goal-judge-feedback round=\"%d\">\n", rec.Round)
	if g != nil {
		fmt.Fprintf(&b, "Objective: %s\n", strings.TrimSpace(g.Objective))
	}
	b.WriteString("Verdict: continue\n")
	if strings.TrimSpace(rec.Reason) != "" {
		fmt.Fprintf(&b, "Reason: %s\n", strings.TrimSpace(rec.Reason))
	}
	if len(rec.MissingItems) > 0 {
		b.WriteString("Missing items:\n")
		for _, item := range rec.MissingItems {
			fmt.Fprintf(&b, "- %s\n", strings.TrimSpace(item))
		}
	}
	if strings.TrimSpace(rec.Feedback) != "" {
		fmt.Fprintf(&b, "Feedback: %s\n", strings.TrimSpace(rec.Feedback))
	}
	b.WriteString("Continue working to complete and verify the missing items above. If the Judge missed existing completed work, cite the exact file paths and verification evidence.\n")
	b.WriteString("</goal-judge-feedback>\n</system-reminder>")
	return b.String()
}

// FormatGoalStatusMarkdown renders a clean human-readable status summary for `/goal status`.
func FormatGoalStatusMarkdown(g *GoalState, now time.Time) string {
	if g == nil {
		return "No active goal in this session.\n\nStart one with `/goal <objective>` or `/goal 1h <objective>` (also supports `--time <spec>` and `--until-time <spec>`)."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "### Goal Status (`%s`)\n", g.Phase)
	if g.PausedByHuman {
		b.WriteString("- **Paused by human**: yes (run `/goal resume` to continue)\n")
	}
	if strings.TrimSpace(g.Objective) != "" {
		fmt.Fprintf(&b, "- **Objective**: %s\n", strings.TrimSpace(g.Objective))
	} else if strings.TrimSpace(g.RawPrompt) != "" {
		fmt.Fprintf(&b, "- **Prompt**: %s\n", strings.TrimSpace(g.RawPrompt))
	}
	if len(g.CompletionCriteria) > 0 {
		b.WriteString("- **Completion criteria**:\n")
		for i, c := range g.CompletionCriteria {
			fmt.Fprintf(&b, "  %d. %s\n", i+1, strings.TrimSpace(c))
		}
	}
	if g.HasDeadline() {
		rem := FormatGoalRemaining(g.RemainingMs(now.UnixMilli()))
		dl := time.UnixMilli(g.DeadlineAt).UTC().Format(time.RFC3339)
		fmt.Fprintf(&b, "- **Deadline**: %s (%s remaining)\n", dl, rem)
	} else {
		b.WriteString("- **Deadline**: unlimited\n")
	}
	fmt.Fprintf(&b, "- **Judge rounds**: %d / %d\n", g.JudgeRounds, g.EffectiveMaxJudgeRounds())
	if len(g.ProgressNotes) > 0 {
		b.WriteString("- **Recent progress**:\n")
		start := 0
		if len(g.ProgressNotes) > 5 {
			start = len(g.ProgressNotes) - 5
		}
		for _, n := range g.ProgressNotes[start:] {
			fmt.Fprintf(&b, "  - %s\n", strings.TrimSpace(n))
		}
	}
	if len(g.JudgeHistory) > 0 {
		last := g.JudgeHistory[len(g.JudgeHistory)-1]
		fmt.Fprintf(&b, "- **Latest Judge verdict** (round %d): `%s` — %s\n", last.Round, last.Verdict, strings.TrimSpace(last.Reason))
	}
	return strings.TrimRight(b.String(), "\n")
}
