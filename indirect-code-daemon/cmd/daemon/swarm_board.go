package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"indirect/indirect-code-daemon/internal/durable"
)

const (
	swarmPhaseOpen   = "open"
	swarmPhaseClosed = "closed"

	swarmRoleCoordinator = "coordinator"
	swarmRoleWorker      = "worker"
	swarmRoleMonitor     = "monitor"

	swarmRunWorking = "working"
	swarmRunWaiting = "waiting"
	swarmRunStopped = "stopped"
	swarmRunKilled  = "killed"

	swarmWakeWorking  = "working"
	swarmWakeMentions = "mentions"
	swarmWakeAnything = "anything"

	swarmMsgKindBrief   = "brief"
	swarmMsgKindPost    = "post"
	swarmMsgKindControl = "control"

	swarmDefaultTailLimit = 200
	swarmMaxBoardPage     = 500
	swarmMaxPlanBytes     = 64 * 1024
)

// ---- Shared Wire Contract Types (1:1 with web/src/indirect-code/) ----

type SwarmControlPayload struct {
	Op      string              `json:"op"`
	Channel string              `json:"channel"`
	Topic   string              `json:"topic,omitempty"`
	Members []string            `json:"members,omitempty"`
	Prev    map[string][]string `json:"prev,omitempty"`
	Next    map[string][]string `json:"next,omitempty"`
}

type SwarmBoardMessage struct {
	Seq       int                  `json:"seq"`
	Agent     string               `json:"agent"`
	Text      string               `json:"text"`
	Time      string               `json:"time"` // ISO-8601 UTC
	RequestID string               `json:"requestId,omitempty"`
	Kind      string               `json:"kind,omitempty"` // "brief" | "post" | "control"
	Channel   string               `json:"channel,omitempty"`
	Control   *SwarmControlPayload `json:"control,omitempty"`
	Refs      []int                `json:"refs,omitempty"`
}

type SwarmChannelInfo struct {
	Name        string   `json:"name"`
	Topic       string   `json:"topic,omitempty"`
	CreatedBy   string   `json:"createdBy"`
	CreatedSeq  int      `json:"createdSeq"`
	ArchivedSeq int      `json:"archivedSeq,omitempty"`
	Members     []string `json:"members"`
}

type SwarmPlanGoal struct {
	Title string `json:"title"`
	Line  string `json:"line,omitempty"`
}

type SwarmPlanThread struct {
	ID    string   `json:"id"`
	Title string   `json:"title"`
	Goal  string   `json:"goal,omitempty"`
	Tasks []string `json:"tasks"`
}

type SwarmPlan struct {
	Goal    *SwarmPlanGoal    `json:"goal,omitempty"`
	Tasks   map[string]string `json:"tasks,omitempty"`
	Threads []SwarmPlanThread `json:"threads,omitempty"`
}

type SwarmScreenshotRef struct {
	ID      string `json:"id"`
	Seq     int    `json:"seq"`
	Agent   string `json:"agent"`
	Path    string `json:"path"`
	Caption string `json:"caption"`
	Time    string `json:"time"`
}

type SwarmStallAlert struct {
	Seq      int    `json:"seq"`
	Agent    string `json:"agent"`
	Target   string `json:"target"`
	Text     string `json:"text"`
	Time     string `json:"time"`
	Resolved bool   `json:"resolved,omitempty"`
}

type SwarmMember struct {
	Name               string   `json:"name"`
	ConversationID     string   `json:"conversationId"`
	Role               string   `json:"role"` // "coordinator" | "worker" | "monitor"
	AddedBy            string   `json:"addedBy,omitempty"`
	RunState           string   `json:"runState"` // "working" | "waiting" | "stopped" | "killed"
	WakeMode           string   `json:"wakeMode"` // "working" | "mentions" | "anything"
	WaitSince          int      `json:"waitSince"`
	LastReadSeq        int      `json:"lastReadSeq"`
	LastPostSeq        int      `json:"lastPostSeq,omitempty"`
	LastPostTime       string   `json:"lastPostTime,omitempty"`
	Model              string   `json:"model"`
	ModelDisplayName   string   `json:"modelDisplayName,omitempty"`
	WorkspaceMode      string   `json:"workspaceMode"` // "inherit" | "share" | "branch"
	WorkspacePath      string   `json:"workspacePath,omitempty"`
	BaseRevision       string   `json:"baseRevision,omitempty"`
	Channels           []string `json:"channels,omitempty"`
	ActiveBgCount      int      `json:"activeBgCount,omitempty"`
	ActiveBgLabel      string   `json:"activeBgLabel,omitempty"`
	LastError          string   `json:"lastError,omitempty"`
	LastErrorKind      string   `json:"lastErrorKind,omitempty"` // "quota" | "error" | ""
	HasPendingApproval bool     `json:"hasPendingApproval,omitempty"`
	Killed             bool     `json:"killed"`
	CreatedAt          int64    `json:"createdAt"`
}

type SwarmStateSnapshot struct {
	SwarmID              string               `json:"swarmId"`
	CoordinatorSessionID string               `json:"coordinatorSessionId"`
	Title                string               `json:"title"`
	Phase                string               `json:"phase"` // "open" | "closed"
	HeadSeq              int                  `json:"headSeq"`
	TailFromSeq          int                  `json:"tailFromSeq"`
	TotalMessages        int                  `json:"totalMessages"`
	Members              []SwarmMember        `json:"members"`
	Messages             []SwarmBoardMessage  `json:"messages"`
	PinnedMessages       []SwarmBoardMessage  `json:"pinnedMessages,omitempty"`
	Channels             []SwarmChannelInfo   `json:"channels,omitempty"`
	Plan                 *SwarmPlan           `json:"plan,omitempty"`
	Screenshots          []SwarmScreenshotRef `json:"screenshots,omitempty"`
	StallBanner          *SwarmStallAlert     `json:"stallBanner,omitempty"`
	ReplyAsk             string               `json:"replyAsk,omitempty"`
	CreatedAt            int64                `json:"createdAt"`
	UpdatedAt            int64                `json:"updatedAt"`
}

// ---- Durable On-Disk State (state.json) ----

type swarmWakeOutboxEntry struct {
	ID         string `json:"id"`
	Member     string `json:"member"`
	TriggerSeq int    `json:"triggerSeq"`
	Kind       string `json:"kind"` // "board" | "member_error" | "model_switched" | "restart" | "steer"
	DedupKey   string `json:"dedupKey,omitempty"`
	Text       string `json:"text,omitempty"`
	CreatedAt  int64  `json:"createdAt"`
	Attempts   int    `json:"attempts,omitempty"`
}

type swarmMemberState struct {
	SwarmMember
	SourceCWD          string `json:"sourceCwd,omitempty"`
	LastNudgedSeq      int    `json:"lastNudgedSeq,omitempty"`
	LastParkBlockedSeq int    `json:"lastParkBlockedSeq,omitempty"`
	LeaseEpoch         int64  `json:"leaseEpoch,omitempty"`
	LeaseUntil         int64  `json:"leaseUntil,omitempty"`
	DesiredModel       string `json:"desiredModel,omitempty"`
	AppliedModel       string `json:"appliedModel,omitempty"`
	TurnOwnPostSeq     int    `json:"turnOwnPostSeq,omitempty"`
	TurnWaitRequested  bool   `json:"turnWaitRequested,omitempty"`
	TurnWaitSince      int    `json:"turnWaitSince,omitempty"`
	TurnWaitMode       string `json:"turnWaitMode,omitempty"`
	ForkSource         string `json:"forkSource,omitempty"`
	ForkDisambigSent   bool   `json:"forkDisambigSent,omitempty"`
	InitialBriefSeq    int    `json:"initialBriefSeq,omitempty"`
}

type swarmStallMonitorState struct {
	RepingedKey     string `json:"repingedKey,omitempty"`
	RepingedSeq     int    `json:"repingedSeq,omitempty"`
	LastAlertKey    string `json:"lastAlertKey,omitempty"`
	AlertCount      int    `json:"alertCount,omitempty"`
	TicksSinceAlert int    `json:"ticksSinceAlert,omitempty"`
	LastBoardHead   int    `json:"lastBoardHead,omitempty"`
}

type swarmDiskState struct {
	Version              int                          `json:"version"`
	SwarmID              string                       `json:"swarmId"`
	CoordinatorSessionID string                       `json:"coordinatorSessionId"`
	Title                string                       `json:"title"`
	Phase                string                       `json:"phase"`
	NextSeq              int                          `json:"nextSeq"`
	Members              map[string]*swarmMemberState `json:"members"`
	PendingWakes         []swarmWakeOutboxEntry       `json:"pendingWakes,omitempty"`
	StallBanner          *SwarmStallAlert             `json:"stallBanner,omitempty"`
	StallMonitor         swarmStallMonitorState       `json:"stallMonitor,omitempty"`
	ReplyAsk             string                       `json:"replyAsk,omitempty"`
	RestartNoticePending bool                         `json:"restartNoticePending,omitempty"`
	CreatedAt            int64                        `json:"createdAt"`
	UpdatedAt            int64                        `json:"updatedAt"`
}

// ---- Storage Helpers (<root>/swarms/<swarmId>/) ----

func swarmDir(rootDir, swarmID string) string {
	if rootDir == "" || !validSessionID(swarmID) {
		return ""
	}
	return filepath.Join(rootDir, "swarms", swarmID)
}

func swarmBoardPath(rootDir, swarmID string) string {
	dir := swarmDir(rootDir, swarmID)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "board.jsonl")
}

func swarmStatePath(rootDir, swarmID string) string {
	dir := swarmDir(rootDir, swarmID)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "state.json")
}

func swarmPlanPath(rootDir, swarmID string) string {
	dir := swarmDir(rootDir, swarmID)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "plan.json")
}

func swarmScratchDir(rootDir, swarmID string) string {
	dir := swarmDir(rootDir, swarmID)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "scratch")
}

func ensureSwarmScratchDir(rootDir, swarmID string) string {
	dir := swarmScratchDir(rootDir, swarmID)
	if dir == "" {
		return ""
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	return dir
}

func swarmNowISO() string {
	return time.Now().UTC().Format(time.RFC3339)
}

// loadSwarmBoard reads board.jsonl, recovering from any torn trailing line by
// truncating the file back to the last valid newline-terminated JSON entry.
func loadSwarmBoard(path string) ([]SwarmBoardMessage, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}

	var msgs []SwarmBoardMessage
	validBytes := 0
	offset := 0
	truncated := false
	for offset < len(raw) {
		nl := bytes.IndexByte(raw[offset:], '\n')
		var line []byte
		nextOffset := len(raw)
		hasNewline := false
		if nl >= 0 {
			line = raw[offset : offset+nl]
			nextOffset = offset + nl + 1
			hasNewline = true
		} else {
			line = raw[offset:]
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if hasNewline {
				validBytes = nextOffset
			}
			offset = nextOffset
			continue
		}
		// Unmarshal supporting both requestId and request_id on disk.
		var diskRow struct {
			SwarmBoardMessage
			RequestIDAlt string `json:"request_id,omitempty"`
		}
		if err := json.Unmarshal(trimmed, &diskRow); err != nil || diskRow.Seq <= 0 {
			// Torn tail (or partial last line): truncate cleanly at validBytes.
			if !hasNewline || nextOffset == len(raw) {
				truncated = true
				break
			}
			// Interior malformed line: skip defensively without crashing boot.
			offset = nextOffset
			continue
		}
		msg := diskRow.SwarmBoardMessage
		if msg.RequestID == "" && diskRow.RequestIDAlt != "" {
			msg.RequestID = diskRow.RequestIDAlt
		}
		if msg.Kind == "" {
			if msg.Control != nil {
				msg.Kind = swarmMsgKindControl
			} else {
				msg.Kind = swarmMsgKindPost
			}
		}
		msgs = append(msgs, msg)
		if hasNewline {
			validBytes = nextOffset
		} else {
			// Valid JSON line without trailing newline: normalize by appending newline on next write.
			validBytes = len(raw)
		}
		offset = nextOffset
	}

	if truncated {
		if f, err := os.OpenFile(path, os.O_WRONLY, 0o600); err == nil {
			_ = f.Truncate(int64(validBytes))
			_ = f.Sync()
			_ = f.Close()
		}
	}
	sort.Slice(msgs, func(i, j int) bool { return msgs[i].Seq < msgs[j].Seq })
	return msgs, nil
}

// appendSwarmBoardLine appends one JSONL entry with O_APPEND and fsync.
func appendSwarmBoardLine(path string, msg SwarmBoardMessage) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	line, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	// If existing file lacks trailing newline (e.g. recovered), prepend one.
	prefixNewline := false
	if info, err := os.Stat(path); err == nil && info.Size() > 0 {
		if f, oerr := os.Open(path); oerr == nil {
			var last [1]byte
			if _, rerr := f.ReadAt(last[:], info.Size()-1); rerr == nil && last[0] != '\n' {
				prefixNewline = true
			}
			_ = f.Close()
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if prefixNewline {
		buf.WriteByte('\n')
	}
	buf.Write(line)
	buf.WriteByte('\n')
	if _, err := f.Write(buf.Bytes()); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func saveSwarmDiskState(path string, st *swarmDiskState) error {
	if st == nil {
		return errors.New("nil swarm state")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return durable.Write(path, raw)
}

func loadSwarmDiskState(path string) (*swarmDiskState, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var st swarmDiskState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, err
	}
	if st.Members == nil {
		st.Members = map[string]*swarmMemberState{}
	}
	if st.Phase == "" {
		st.Phase = swarmPhaseOpen
	}
	return &st, nil
}

func saveSwarmPlan(path string, plan *SwarmPlan) error {
	if plan == nil {
		return errors.New("plan is nil")
	}
	raw, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return err
	}
	if len(raw) > swarmMaxPlanBytes {
		return fmt.Errorf("plan.json exceeds maximum size of %d bytes (got %d)", swarmMaxPlanBytes, len(raw))
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return durable.Write(path, raw)
}

func loadSwarmPlan(path string) (*SwarmPlan, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(raw) == 0 || len(raw) > swarmMaxPlanBytes {
		return nil, nil
	}
	var plan SwarmPlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return nil, err
	}
	return &plan, nil
}

func validateAndParseSwarmPlan(raw json.RawMessage) (*SwarmPlan, error) {
	if len(raw) == 0 {
		return nil, errors.New("plan payload is required")
	}
	if len(raw) > swarmMaxPlanBytes {
		return nil, fmt.Errorf("plan payload exceeds maximum size of %d bytes", swarmMaxPlanBytes)
	}
	var plan SwarmPlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return nil, fmt.Errorf("invalid swarm_plan JSON: %w", err)
	}
	if plan.Goal != nil {
		plan.Goal.Title = strings.TrimSpace(plan.Goal.Title)
		plan.Goal.Line = strings.TrimSpace(plan.Goal.Line)
	}
	if plan.Goal == nil || plan.Goal.Title == "" {
		return nil, errors.New("plan.goal.title is required")
	}
	for i := range plan.Threads {
		plan.Threads[i].ID = strings.TrimSpace(plan.Threads[i].ID)
		plan.Threads[i].Title = strings.TrimSpace(plan.Threads[i].Title)
		plan.Threads[i].Goal = strings.TrimSpace(plan.Threads[i].Goal)
		if plan.Threads[i].Tasks == nil {
			plan.Threads[i].Tasks = []string{}
		}
	}
	if err := validateSwarmPlanTasks(&plan); err != nil {
		return nil, err
	}
	return &plan, nil
}

func validateSwarmPlanTasks(plan *SwarmPlan) error {
	if plan == nil {
		return errors.New("plan is nil")
	}
	for taskName := range plan.Tasks {
		if strings.EqualFold(strings.TrimSpace(taskName), swarmRoleCoordinator) {
			return errors.New(`swarm_plan tasks must only name workers, never "coordinator"`)
		}
	}
	for _, th := range plan.Threads {
		for _, taskName := range th.Tasks {
			if strings.EqualFold(strings.TrimSpace(taskName), swarmRoleCoordinator) {
				return errors.New(`swarm_plan tasks must only name workers, never "coordinator"`)
			}
		}
	}
	return nil
}

func cloneSwarmBoardMessage(m SwarmBoardMessage) SwarmBoardMessage {
	cp := m
	if len(m.Refs) > 0 {
		cp.Refs = append([]int(nil), m.Refs...)
	}
	if m.Control != nil {
		ctrl := *m.Control
		if len(m.Control.Members) > 0 {
			ctrl.Members = append([]string(nil), m.Control.Members...)
		}
		if len(m.Control.Prev) > 0 {
			ctrl.Prev = make(map[string][]string, len(m.Control.Prev))
			for k, v := range m.Control.Prev {
				if v != nil {
					ctrl.Prev[k] = append([]string(nil), v...)
				} else {
					ctrl.Prev[k] = nil
				}
			}
		}
		if len(m.Control.Next) > 0 {
			ctrl.Next = make(map[string][]string, len(m.Control.Next))
			for k, v := range m.Control.Next {
				if v != nil {
					ctrl.Next[k] = append([]string(nil), v...)
				} else {
					ctrl.Next[k] = nil
				}
			}
		}
		cp.Control = &ctrl
	}
	return cp
}

func cloneSwarmMember(m SwarmMember) SwarmMember {
	cp := m
	if len(m.Channels) > 0 {
		cp.Channels = append([]string(nil), m.Channels...)
	}
	return cp
}

func cloneSwarmPlan(p *SwarmPlan) *SwarmPlan {
	if p == nil {
		return nil
	}
	cp := &SwarmPlan{}
	if p.Goal != nil {
		g := *p.Goal
		cp.Goal = &g
	}
	if len(p.Tasks) > 0 {
		cp.Tasks = make(map[string]string, len(p.Tasks))
		for k, v := range p.Tasks {
			cp.Tasks[k] = v
		}
	}
	if len(p.Threads) > 0 {
		cp.Threads = make([]SwarmPlanThread, len(p.Threads))
		for i, th := range p.Threads {
			cp.Threads[i] = SwarmPlanThread{
				ID:    th.ID,
				Title: th.Title,
				Goal:  th.Goal,
				Tasks: append([]string(nil), th.Tasks...),
			}
		}
	}
	return cp
}
