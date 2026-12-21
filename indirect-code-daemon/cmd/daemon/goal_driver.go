package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/apps"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

// goalProviderFn resolves a provider.Client and provider.Model for Goal Distiller
// and Goal Judge calls. Nil in production (uses gatewayModel + NewGatewayAnthropic).
// Tests inject a deterministic fake client via sessionSupervisor.testGoalClientFn.
type goalProviderFn func(ctx context.Context, modelID string) (provider.Client, provider.Model, string)

// goalDeferredNotice carries a mid-turn Goal Mode steer reminder buffered until
// the next clean workerRefreshMsg step boundary (KV-cache safe, never splits
// an open tool_use -> tool_result batch).
type goalDeferredNotice struct {
	kind     string // "updated" | "milestone" | "resume" | "reanchor"
	text     string
	dedupKey string
}

// pendingGoalActivation holds in-flight /goal activation or live-edit state
// across the async Distiller call and optional clarification popup.
type pendingGoalActivation struct {
	opID            uint64
	isEdit          bool
	rawPrompt       string
	timeSpec        string
	hasTimeSpec     bool
	clearDeadline   bool
	deadlineAt      int64
	totalDurationMs int64
	attachmentIDs   []string
	model           string
	yolo            bool
	options         *SessionOptions
	fromSlash       bool
	slashRaw        string
	priorGoal       *core.GoalState
	clarifications  []goalDistillQA
	clarifyReq      *tools.QuestionRequest
}

func (a *sessionActor) goalNow() time.Time {
	if a != nil && a.goalClock != nil {
		return a.goalClock()
	}
	return time.Now()
}

func (a *sessionActor) hasActiveGoal() bool {
	return a != nil && a.rec != nil && !isChildSession(a.rec) && a.rec.Goal != nil && a.rec.Goal.IsActive()
}

func (a *sessionActor) isGoalWrapUp() bool {
	return a != nil && (a.goalInWrapUpTurn || (a.rec != nil && a.rec.Goal != nil && a.rec.Goal.WrapUpRequested))
}

func (a *sessionActor) hasGoalInProgress() bool {
	if a == nil || a.rec == nil || isChildSession(a.rec) {
		return false
	}
	return a.hasActiveGoal() || a.goalPendingAct != nil || a.goalPendingWrapUp || a.goalInWrapUpTurn || a.goalJudgeInFlight
}

// settleAppBuilderIfIdle reconciles an undeployed app_builder draft stuck in
// PhaseBuilding once its goal settles into a non-active state (paused, cleared,
// blocked, time_limited, or complete) while idle. Deployed apps in PhaseReady
// are unaffected (appsSupervisor.OnBuilderTurnFinished is a no-op outside
// PhaseBuilding).
func (a *sessionActor) settleAppBuilderIfIdle(ok bool, cancelReason, errMsg string) {
	if a == nil || a.closing || a.rec == nil || !isAppBuilderRecord(a.rec) || a.rec.AppID == "" || a.appsSup == nil {
		return
	}
	if a.state != stateIdle || a.hasGoalInProgress() {
		return
	}
	a.appsSup.OnBuilderTurnFinished(a.rec.AppID, ok, cancelReason, errMsg)
}

func (a *sessionActor) nextGoalOpID() uint64 {
	a.goalOpID++
	return a.goalOpID
}

func (a *sessionActor) clearGoalTimers() {
	a.goalTimerGen++
	if a.goalTimer != nil {
		a.goalTimer.Stop()
		a.goalTimer = nil
	}
}

func (a *sessionActor) cancelGoalOp() {
	a.goalOpID++
	if a.goalOpCancel != nil {
		a.goalOpCancel()
		a.goalOpCancel = nil
	}
	a.goalJudgeInFlight = false
}

func defaultGoalModel(cfg *DaemonConfig) string {
	if cfg == nil {
		return ""
	}
	if m := strings.TrimSpace(cfg.Settings.Model); m != "" {
		return m
	}
	if cfg.LastSelection != nil {
		return strings.TrimSpace(cfg.LastSelection.Model)
	}
	return ""
}

func (a *sessionActor) resolveGoalProvider(ctx context.Context, cfg *DaemonConfig, clientFn goalProviderFn, modelID string) (provider.Client, provider.Model, string) {
	if clientFn != nil {
		return clientFn(ctx, modelID)
	}
	if cfg == nil {
		return nil, provider.Model{ID: modelID}, modelID
	}
	resolvedID := strings.TrimSpace(modelID)
	if resolvedID == "" {
		resolvedID = defaultGoalModel(cfg)
	}
	info := gatewayModel(ctx, cfg.GatewayURL, cfg.DaemonToken, resolvedID)
	if info.ID != "" {
		resolvedID = info.ID
	}
	if resolvedID == "" {
		return nil, info, ""
	}
	apiBase := gatewayAPIBase(cfg.GatewayURL)
	client := provider.WithHTTPClient(
		provider.NewGatewayAnthropic(cfg.APIKey, apiBase, info),
		provider.NewHTTPClientWithProxy(cfg.Settings.Insecure, cfg.Settings.HTTPProxy),
	)
	return client, info, resolvedID
}

func (a *sessionActor) markGoalTerminalAttentionLocked(phase string) {
	if a == nil || a.rec == nil || isChildSession(a.rec) || a.state == statePersist {
		return
	}
	var kind string
	switch phase {
	case core.GoalPhaseComplete:
		kind = "completed"
	case core.GoalPhaseBlocked, core.GoalPhaseTimeLimited:
		kind = "error"
	default:
		return
	}
	a.rec.AttentionSeq++
	a.rec.AttentionKind = kind
	if a.wal != nil {
		_ = a.saveOrAppend(walEvent{Type: walTypeMeta})
	}
}

func (a *sessionActor) persistGoalLocked(clear bool) error {
	if a.rec == nil {
		return nil
	}
	ev := walEvent{Type: walTypeGoal, ClearGoal: clear}
	if !clear && a.rec.Goal != nil {
		ev.Goal = a.rec.Goal.Clone()
	}
	if err := a.saveOrAppend(ev); err != nil {
		return err
	}
	a.pingChange()
	a.emit(map[string]any{
		"type":      "goal_updated",
		"hostId":    a.hostID(),
		"sessionId": a.id,
		"goal":      a.rec.Goal.Clone(),
	})
	if a.state == stateIdle {
		a.emit(map[string]any{
			"type":    "session_data",
			"hostId":  a.hostID(),
			"session": stampHarnessSessionPayload(sessionPayloadPaged(a.rec, 0), a.rec),
		})
	}
	return nil
}

// armGoalTimers schedules the single actor-owned deadline/milestone timer for
// the next pending milestone or DeadlineAt. Always safe to call repeatedly.
func (a *sessionActor) armGoalTimers() {
	a.clearGoalTimers()
	if !a.hasActiveGoal() || a.rec.Goal.WrapUpRequested || !a.rec.Goal.HasDeadline() {
		return
	}
	g := a.rec.Goal
	nowMs := a.goalNow().UnixMilli()
	nextAt := g.DeadlineAt
	if ms, ok := core.NextPendingGoalMilestone(g); ok && ms.FireAt < nextAt {
		nextAt = ms.FireAt
	}
	delay := time.Duration(nextAt-nowMs) * time.Millisecond
	if delay < 0 {
		delay = 0
	}
	timerGen := a.goalTimerGen
	inbox, done, sid := a.inbox, a.done, a.id
	a.goalTimer = time.AfterFunc(delay, func() {
		select {
		case inbox <- Envelope{SessionID: sid, Payload: goalTimerFireMsg{timerGen: timerGen}}:
		case <-done:
		}
	})
}

func (a *sessionActor) consumePendingGoalReminders() string {
	if len(a.goalPendingReminders) == 0 {
		return ""
	}
	out := strings.Join(a.goalPendingReminders, "\n\n")
	a.goalPendingReminders = nil
	return out
}

func (a *sessionActor) appendPendingGoalReminder(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	for _, existing := range a.goalPendingReminders {
		if existing == text {
			return
		}
	}
	a.goalPendingReminders = append(a.goalPendingReminders, text)
}

// pauseGoalByHuman transitions any active or clarifying goal to paused with
// PausedByHuman = true so neither the model, nor the Judge, nor crash recovery
// can ever auto-resume it without an explicit human /goal resume or new /goal.
func (a *sessionActor) pauseGoalByHuman(reason string) bool {
	if a == nil || a.rec == nil || isChildSession(a.rec) {
		return false
	}
	a.clearGoalTimers()
	a.cancelGoalOp()
	a.goalPendingAct = nil
	a.goalPendingWrapUp = false
	a.goalInWrapUpTurn = false
	a.goalPendingReminders = nil
	a.goalInitReminder = ""

	if a.rec.Goal == nil {
		return false
	}
	g := a.rec.Goal
	if g.Phase == core.GoalPhaseComplete || g.Phase == core.GoalPhaseTimeLimited {
		return false
	}
	if g.Phase == core.GoalPhasePaused && g.PausedByHuman {
		return true
	}
	g.PausedByHuman = true
	g.Phase = core.GoalPhasePaused
	g.BumpRevision(a.goalNow().UnixMilli())
	trace("goal.pause.human", map[string]any{"sid": a.id, "goalId": g.ID, "reason": reason, "rev": g.Revision})
	if a.state != statePersist {
		_ = a.persistGoalLocked(false)
	}
	return true
}

func (a *sessionActor) replyGoalCmd(ch chan any, res goalCmdResult) {
	if ch == nil {
		return
	}
	select {
	case ch <- res:
	default:
	}
}

func (a *sessionActor) appendGoalSlashReply(command, reply string) {
	if strings.TrimSpace(command) == "" || strings.TrimSpace(reply) == "" {
		return
	}
	a.onSlashReply(slashReplyMsg{Command: command, Reply: reply})
}

// ---- /goal and WS Goal commands ----

func (a *sessionActor) onGoalCmd(m goalCmdMsg) {
	if a.closing || a.persistErr != nil || a.rec == nil {
		a.replyGoalCmd(m.Reply, goalCmdResult{Error: "Session storage is unavailable; retry after recovery"})
		return
	}
	if isChildSession(a.rec) {
		a.replyGoalCmd(m.Reply, goalCmdResult{Error: "Goal Mode is only available on root sessions (not subagents or Swarm workers)"})
		return
	}
	a.touch()
	now := a.goalNow()
	nowMs := now.UnixMilli()

	switch strings.ToLower(strings.TrimSpace(m.Op)) {
	case "get":
		a.replyGoalCmd(m.Reply, goalCmdResult{Accepted: true, Goal: a.rec.Goal.Clone()})

	case "status":
		md := core.FormatGoalStatusMarkdown(a.rec.Goal, now)
		if m.FromSlash && a.state == stateIdle {
			a.appendGoalSlashReply(m.SlashRaw, md)
		} else if m.FromSlash {
			a.emit(map[string]any{"type": "system_notice", "hostId": a.hostID(), "sessionId": a.id, "text": md})
		}
		a.replyGoalCmd(m.Reply, goalCmdResult{Accepted: true, Goal: a.rec.Goal.Clone(), Message: md})

	case "pause":
		if a.rec.Goal == nil {
			a.replyGoalCmd(m.Reply, goalCmdResult{Error: "No active goal in this session"})
			return
		}
		if a.rec.Goal.Phase == core.GoalPhaseComplete || a.rec.Goal.Phase == core.GoalPhaseTimeLimited {
			a.replyGoalCmd(m.Reply, goalCmdResult{Error: fmt.Sprintf("Goal is already %s", a.rec.Goal.Phase)})
			return
		}
		// Dismiss any open goal clarification popup cleanly.
		if a.state == stateAwaitQ && a.pending != nil && a.pending.goalClarify != nil {
			qid := a.pending.id
			a.clearPending()
			a.setState(stateIdle)
			a.emit(map[string]any{"type": "question_resolved", "hostId": a.hostID(), "sessionId": a.id, "questionId": qid})
		}
		a.pauseGoalByHuman("goal_pause_cmd")
		a.settleAppBuilderIfIdle(false, "user", "")
		msg := "Goal paused. Run `/goal resume` to continue."
		if m.FromSlash && a.state == stateIdle {
			a.appendGoalSlashReply(m.SlashRaw, msg)
		} else if m.FromSlash {
			a.emit(map[string]any{"type": "system_notice", "hostId": a.hostID(), "sessionId": a.id, "text": msg})
		}
		a.replyGoalCmd(m.Reply, goalCmdResult{Accepted: true, Goal: a.rec.Goal.Clone(), Message: msg})

	case "clear":
		if a.state == stateAwaitQ && a.pending != nil && a.pending.goalClarify != nil {
			qid := a.pending.id
			a.clearPending()
			a.setState(stateIdle)
			a.emit(map[string]any{"type": "question_resolved", "hostId": a.hostID(), "sessionId": a.id, "questionId": qid})
		}
		a.clearGoalTimers()
		a.cancelGoalOp()
		a.goalPendingAct = nil
		a.goalPendingReminders = nil
		a.goalPendingWrapUp = false
		a.goalInWrapUpTurn = false
		a.goalInitReminder = ""
		a.rec.Goal = nil
		if err := a.persistGoalLocked(true); err != nil {
			a.replyGoalCmd(m.Reply, goalCmdResult{Error: err.Error()})
			return
		}
		a.settleAppBuilderIfIdle(false, "user", "")
		msg := "Goal cleared."
		if m.FromSlash && a.state == stateIdle {
			a.appendGoalSlashReply(m.SlashRaw, msg)
		} else if m.FromSlash {
			a.emit(map[string]any{"type": "system_notice", "hostId": a.hostID(), "sessionId": a.id, "text": msg})
		}
		a.replyGoalCmd(m.Reply, goalCmdResult{Accepted: true, Goal: nil, Message: msg})

	case "resume":
		if a.rec.Goal == nil {
			a.replyGoalCmd(m.Reply, goalCmdResult{Error: "No goal in this session to resume"})
			return
		}
		g := a.rec.Goal
		switch g.Phase {
		case core.GoalPhaseComplete:
			a.replyGoalCmd(m.Reply, goalCmdResult{Error: "Goal is already complete; start a new one with /goal <prompt>"})
			return
		case core.GoalPhaseTimeLimited:
			a.replyGoalCmd(m.Reply, goalCmdResult{Error: "Goal deadline already expired; extend it with /goal <duration> [notes]"})
			return
		case core.GoalPhaseClarifying:
			if strings.TrimSpace(g.Objective) == "" {
				a.replyGoalCmd(m.Reply, goalCmdResult{Error: "Goal clarification was not completed; start again with /goal <prompt>"})
				return
			}
		}
		g.PausedByHuman = false
		g.Phase = core.GoalPhaseActive
		g.WrapUpRequested = false
		g.StallRounds = 0
		g.ConsecutiveBlockAttempts = 0
		g.AgentClaimedComplete = false
		g.AgentCompleteSummary = ""
		g.AgentBlockedReason = ""
		g.AgentBlockedNeedsHuman = false
		g.BumpRevision(nowMs)
		if err := a.persistGoalLocked(false); err != nil {
			a.replyGoalCmd(m.Reply, goalCmdResult{Error: err.Error()})
			return
		}
		if g.HasDeadline() && nowMs >= g.DeadlineAt {
			a.replyGoalCmd(m.Reply, goalCmdResult{Accepted: true, Goal: g.Clone(), Message: "Goal deadline already passed; wrapping up."})
			a.onGoalDeadlineExpired()
			return
		}
		a.armGoalTimers()
		resumeNote := core.FormatGoalPostCompactionReminder(g, now)
		resumeNote = strings.Replace(resumeNote, "[Goal Re-Anchor After Context Compaction]", "[Goal Resumed by User]", 1)
		if a.state == stateIdle {
			_ = a.startTurnWithMetaOpts(resumeNote, nil, m.Model, map[string]string{"goal_delivery": "resume"}, false)
		} else if a.state == stateRunning || a.state == stateAwaitAppr || a.state == stateAwaitQ {
			a.enqueueDeferredNotice(deferredNotice{
				kind: "goal",
				goal: goalDeferredNotice{
					kind:     "resume",
					text:     resumeNote,
					dedupKey: fmt.Sprintf("resume:%d", g.Revision),
				},
			})
		}
		a.replyGoalCmd(m.Reply, goalCmdResult{Accepted: true, Goal: g.Clone(), Message: "Goal resumed."})

	case "set":
		a.onGoalSetCmd(m, now)

	default:
		a.replyGoalCmd(m.Reply, goalCmdResult{Error: fmt.Sprintf("Unknown goal operation %q", m.Op)})
	}
}

func (a *sessionActor) onGoalSetCmd(m goalCmdMsg, now time.Time) {
	nowMs := now.UnixMilli()
	rawPrompt := strings.TrimSpace(m.RawPrompt)

	var deadlineAt int64
	var totalDurMs int64
	hasDeadlineUpdate := false

	if !m.ClearDeadline && m.HasTimeSpec && strings.TrimSpace(m.TimeSpec) != "" {
		dl, dur, err := core.ParseGoalTimeSpec(m.TimeSpec, now)
		if err != nil {
			a.replyGoalCmd(m.Reply, goalCmdResult{Error: err.Error()})
			return
		}
		deadlineAt = dl.UnixMilli()
		totalDurMs = dur.Milliseconds()
		hasDeadlineUpdate = true
	} else if !m.ClearDeadline && m.DeadlineAt > 0 {
		if m.DeadlineAt <= nowMs {
			a.replyGoalCmd(m.Reply, goalCmdResult{Error: "goal deadline must be in the future"})
			return
		}
		deadlineAt = m.DeadlineAt
		if m.TotalDurationMs > 0 {
			totalDurMs = m.TotalDurationMs
		} else {
			totalDurMs = deadlineAt - nowMs
		}
		hasDeadlineUpdate = true
	}

	if err := validateAttachmentIDs(a.rec, m.AttachmentIDs); err != nil {
		a.replyGoalCmd(m.Reply, goalCmdResult{Error: err.Error()})
		return
	}

	// Determine whether this is a live edit of an existing goal or a brand-new goal.
	// When m.Replace is true, ALWAYS start a brand-new goal (never merge into a
	// prior paused/blocked/time_limited/complete goal). On App Builder sessions,
	// starting a prompted `/goal <spec> <prompt>` after a prior time_limited goal
	// also starts a fresh build pass (while pure deadline extension with empty
	// prompt remains a live edit, and regular work-mode goals stay unchanged).
	isAppBuilder := isAppBuilderRecord(a.rec)
	isEdit := !m.Replace &&
		a.rec.Goal != nil &&
		strings.TrimSpace(a.rec.Goal.Objective) != "" &&
		a.rec.Goal.Phase != core.GoalPhaseComplete &&
		!(isAppBuilder && a.rec.Goal.Phase == core.GoalPhaseTimeLimited && rawPrompt != "")

	if !isEdit && rawPrompt == "" {
		a.replyGoalCmd(m.Reply, goalCmdResult{Error: "Goal description is required (e.g. /goal <objective> or /goal 1h <objective>)"})
		return
	}

	// Dismiss any open goal clarification popup before starting a fresh distill.
	if a.state == stateAwaitQ && a.pending != nil && a.pending.goalClarify != nil {
		qid := a.pending.id
		a.clearPending()
		a.setState(stateIdle)
		a.emit(map[string]any{"type": "question_resolved", "hostId": a.hostID(), "sessionId": a.id, "questionId": qid})
	}

	// Pure deadline-only live edit (e.g. `/goal --time 2h` with no prompt text):
	// update deadline cleanly without calling the distiller.
	if isEdit && rawPrompt == "" && (hasDeadlineUpdate || m.ClearDeadline) {
		a.cancelGoalOp()
		a.goalPendingWrapUp = false
		a.goalInWrapUpTurn = false
		a.goalPendingReminders = nil
		g := a.rec.Goal
		if m.ClearDeadline {
			g.DeadlineAt = 0
			g.TotalDurationMs = 0
			g.PeriodicIntervalMs = 0
			g.FiredMilestones = nil
		} else if hasDeadlineUpdate {
			g.DeadlineAt = deadlineAt
			g.TotalDurationMs = totalDurMs
			g.FiredMilestones = nil
			if g.AppBuilder && totalDurMs > 0 {
				_, g.PeriodicIntervalMs = core.ComputeAppBuilderGoalMilestones(deadlineAt-totalDurMs, deadlineAt, totalDurMs)
			}
		}
		g.PausedByHuman = false
		g.Phase = core.GoalPhaseActive
		g.WrapUpRequested = false
		g.StallRounds = 0
		g.ConsecutiveBlockAttempts = 0
		g.AgentClaimedComplete = false
		g.AgentCompleteSummary = ""
		g.AgentBlockedReason = ""
		g.AgentBlockedNeedsHuman = false
		g.LastMissingSignature = ""
		g.BumpRevision(nowMs)
		if err := a.persistGoalLocked(false); err != nil {
			a.replyGoalCmd(m.Reply, goalCmdResult{Error: err.Error()})
			return
		}
		a.armGoalTimers()
		updatedReminder := core.FormatGoalUpdatedReminder(g, now, "")
		if a.state == stateRunning || a.state == stateAwaitAppr || a.state == stateAwaitQ {
			a.enqueueDeferredNotice(deferredNotice{
				kind: "goal",
				goal: goalDeferredNotice{
					kind:     "updated",
					text:     updatedReminder,
					dedupKey: fmt.Sprintf("updated:%d", g.Revision),
				},
			})
		} else if a.state == stateIdle {
			_ = a.startTurnWithMetaOpts(updatedReminder, nil, m.Model, map[string]string{"goal_delivery": "updated"}, false)
		}
		a.replyGoalCmd(m.Reply, goalCmdResult{Accepted: true, Goal: g.Clone(), Message: "Goal deadline updated."})
		return
	}

	if m.Replace || !isEdit {
		a.clearGoalTimers()
		a.goalPendingWrapUp = false
		a.goalInWrapUpTurn = false
		a.goalPendingReminders = nil
		a.goalInitReminder = ""
	}
	a.cancelGoalOp()
	opID := a.nextGoalOpID()

	var priorGoal *core.GoalState
	if isEdit && a.rec.Goal != nil {
		priorGoal = a.rec.Goal.Clone()
	}

	act := &pendingGoalActivation{
		opID:            opID,
		isEdit:          isEdit,
		rawPrompt:       rawPrompt,
		timeSpec:        m.TimeSpec,
		hasTimeSpec:     hasDeadlineUpdate,
		clearDeadline:   m.ClearDeadline,
		deadlineAt:      deadlineAt,
		totalDurationMs: totalDurMs,
		attachmentIDs:   append([]string(nil), m.AttachmentIDs...),
		model:           m.Model,
		yolo:            m.YOLO,
		options:         cloneQueuedOptions(m.Options),
		fromSlash:       m.FromSlash,
		slashRaw:        m.SlashRaw,
		priorGoal:       priorGoal,
	}
	a.goalPendingAct = act

	// For a new goal, persist a clarifying placeholder immediately so reconnects/UI
	// see the goal is initializing.
	if !isEdit {
		compRev := 0
		if a.rec.Compaction != nil {
			compRev = a.rec.Compaction.Count
		}
		var periodicIntervalMs int64
		if isAppBuilder && totalDurMs > 0 && deadlineAt > 0 {
			_, periodicIntervalMs = core.ComputeAppBuilderGoalMilestones(deadlineAt-totalDurMs, deadlineAt, totalDurMs)
		}
		a.rec.Goal = &core.GoalState{
			ID:                 "goal_" + randomID8(),
			Revision:           1,
			Phase:              core.GoalPhaseClarifying,
			RawPrompt:          rawPrompt,
			CreatedAt:          nowMs,
			UpdatedAt:          nowMs,
			TotalDurationMs:    totalDurMs,
			DeadlineAt:         deadlineAt,
			MaxJudgeRounds:     core.DefaultMaxGoalJudgeRounds,
			LastCompactionRev:  compRev,
			LastJudgeMsgIdx:    a.rec.globalMsgCount(),
			AppBuilder:         isAppBuilder,
			PeriodicIntervalMs: periodicIntervalMs,
		}
		if err := a.persistGoalLocked(false); err != nil {
			a.goalPendingAct = nil
			a.replyGoalCmd(m.Reply, goalCmdResult{Error: err.Error()})
			return
		}
	}

	if isAppBuilder && a.rec.AppID != "" && a.appsSup != nil {
		a.appsSup.MarkBuilding(a.rec.AppID, apps.BuildStageManifest, "Planning your app...")
	}

	allowClarify := a.state == stateIdle
	a.startGoalDistillLocked(act, allowClarify)
	a.replyGoalCmd(m.Reply, goalCmdResult{
		Accepted: true,
		Goal:     a.rec.Goal.Clone(),
		Message:  "Distilling goal definition…",
	})
}

func (a *sessionActor) startGoalDistillLocked(act *pendingGoalActivation, allowClarify bool) {
	if act == nil {
		return
	}
	var cfg *DaemonConfig
	if a.supCfg != nil {
		cfg = a.supCfg.load()
	}
	modelID := act.model
	if modelID == "" && a.rec != nil {
		modelID = a.rec.Model
	}
	if modelID == "" && cfg != nil {
		modelID = defaultGoalModel(cfg)
	}

	hasDeadline := act.hasTimeSpec || (act.priorGoal != nil && act.priorGoal.HasDeadline() && !act.clearDeadline)
	deadlineSummary := ""
	if act.hasTimeSpec && act.totalDurationMs > 0 {
		deadlineSummary = fmt.Sprintf("%s (deadline %s)", core.FormatGoalRemaining(act.totalDurationMs), time.UnixMilli(act.deadlineAt).UTC().Format(time.RFC3339))
	} else if act.priorGoal != nil && act.priorGoal.HasDeadline() && !act.clearDeadline {
		deadlineSummary = fmt.Sprintf("remaining %s (deadline %s)", core.FormatGoalRemaining(act.priorGoal.RemainingMs(a.goalNow().UnixMilli())), time.UnixMilli(act.priorGoal.DeadlineAt).UTC().Format(time.RFC3339))
	}

	isAppBuilder := isAppBuilderRecord(a.rec)
	appContext := ""
	if isAppBuilder && a.rec != nil && a.rec.AppID != "" && a.appsSup != nil {
		liveStatus, liveErr, _ := a.appsSup.RuntimeSnapshot(a.rec.AppID)
		appContext = buildAppBuilderContext(a.appsSup.store, a.rec.AppID, liveStatus, liveErr)
	}

	in := goalDistillInput{
		RawPrompt:          act.rawPrompt,
		PriorGoal:          act.priorGoal.Clone(),
		Clarifications:     append([]goalDistillQA(nil), act.clarifications...),
		AllowClarification: allowClarify,
		HasDeadline:        hasDeadline,
		DeadlineSummary:    deadlineSummary,
		IsAppBuilder:       isAppBuilder,
		AppContext:         appContext,
	}

	ctx, cancel := context.WithCancel(context.Background())
	a.goalOpCancel = cancel
	opID := act.opID
	sid := a.id
	inbox := a.inbox
	done := a.done
	clientFn := a.goalClientFn

	go func() {
		defer cancel()
		client, modelInfo, resolvedModel := a.resolveGoalProvider(ctx, cfg, clientFn, modelID)
		res := distillGoal(ctx, client, modelInfo, resolvedModel, sid, in)
		if ctx.Err() != nil {
			return
		}
		select {
		case inbox <- Envelope{
			SessionID: sid,
			Payload:   goalDistillResultMsg{opID: opID, res: res},
		}:
		case <-done:
		}
	}()
}

func (a *sessionActor) onGoalDistillResult(m goalDistillResultMsg) {
	if a.closing || a.persistErr != nil || a.rec == nil {
		return
	}
	if m.opID != a.goalOpID || a.goalPendingAct == nil || a.goalPendingAct.opID != m.opID {
		return // stale/cancelled distill
	}
	a.goalOpCancel = nil
	act := a.goalPendingAct

	if m.res.Clarification != nil {
		// Only open the interactive clarification popup when the session is idle;
		// if a turn started concurrently, settle cleanly via pass-2 distiller.
		if a.state != stateIdle {
			a.startGoalDistillLocked(act, false)
			return
		}
		qReq := m.res.Clarification
		act.clarifyReq = qReq
		var rec [][]string
		for _, q := range qReq.Questions {
			if len(q.Options) > 0 {
				rec = append(rec, []string{q.Options[0].Label})
			} else {
				rec = append(rec, nil)
			}
		}
		qID := randomID8()
		a.touch()
		a.enterAwait("question", qID, rec)
		a.pending.question = qReq
		a.pending.goalClarify = act
		if a.rec.Goal != nil && !act.isEdit {
			a.rec.Goal.Phase = core.GoalPhaseClarifying
			a.rec.Goal.BumpRevision(a.goalNow().UnixMilli())
			_ = a.saveOrAppend(walEvent{Type: walTypeGoal, Goal: a.rec.Goal.Clone()})
		}
		a.emit(map[string]any{
			"type":       "question_request",
			"hostId":     a.hostID(),
			"sessionId":  a.id,
			"questionId": qID,
			"question":   map[string]any{"id": qID, "questions": qReq.Questions},
		})
		return
	}

	def := m.res.Definition
	if def == nil {
		def = fallbackGoalDefinition(goalDistillInput{
			RawPrompt:      act.rawPrompt,
			PriorGoal:      act.priorGoal,
			Clarifications: act.clarifications,
			IsAppBuilder:   isAppBuilderRecord(a.rec),
		})
	}
	a.finalizeGoalActivation(act, def)
}

func (a *sessionActor) onGoalClarificationResolved(act *pendingGoalActivation, answers [][]string, timedOut bool) {
	if act == nil || a.closing || a.rec == nil {
		return
	}
	if a.goalPendingAct != act {
		return
	}
	var qa []goalDistillQA
	if act.clarifyReq != nil {
		for i, q := range act.clarifyReq.Questions {
			var ans []string
			if i < len(answers) {
				ans = append([]string(nil), answers[i]...)
			}
			if len(ans) == 0 && len(q.Options) > 0 {
				ans = []string{q.Options[0].Label}
			}
			qa = append(qa, goalDistillQA{
				Question: q.Question,
				Answers:  ans,
			})
		}
	}
	act.clarifications = qa
	act.clarifyReq = nil
	if timedOut {
		a.emit(map[string]any{
			"type":      "system_notice",
			"hostId":    a.hostID(),
			"sessionId": a.id,
			"text":      "No clarification response after 15 min — proceeding with the recommended goal defaults.",
		})
	}
	// Pass 2: ALWAYS disallow a second clarification round so it settles cleanly.
	a.startGoalDistillLocked(act, false)
}

func (a *sessionActor) finalizeGoalActivation(act *pendingGoalActivation, def *goalDefinition) {
	now := a.goalNow()
	nowMs := now.UnixMilli()
	a.goalPendingAct = nil
	a.goalPendingWrapUp = false
	a.goalInWrapUpTurn = false

	g := a.rec.Goal
	if g == nil || !act.isEdit {
		compRev := 0
		if a.rec.Compaction != nil {
			compRev = a.rec.Compaction.Count
		}
		id := "goal_" + randomID8()
		createdAt := nowMs
		if g != nil && g.ID != "" {
			id = g.ID
			if g.CreatedAt > 0 {
				createdAt = g.CreatedAt
			}
		}
		g = &core.GoalState{
			ID:                id,
			Revision:          1,
			CreatedAt:         createdAt,
			MaxJudgeRounds:    core.DefaultMaxGoalJudgeRounds,
			LastCompactionRev: compRev,
			LastJudgeMsgIdx:   a.rec.globalMsgCount(),
		}
		a.rec.Goal = g
	}

	g.Phase = core.GoalPhaseActive
	g.PausedByHuman = false
	g.WrapUpRequested = false
	g.AppBuilder = isAppBuilderRecord(a.rec)
	g.RawPrompt = act.rawPrompt
	g.Objective = def.Objective
	g.CompletionCriteria = append([]string(nil), def.CompletionCriteria...)
	g.Notes = def.Notes
	g.UpdatedAt = nowMs
	g.StallRounds = 0
	g.ConsecutiveBlockAttempts = 0
	g.AgentClaimedComplete = false
	g.AgentCompleteSummary = ""
	g.AgentBlockedReason = ""
	g.AgentBlockedNeedsHuman = false
	g.LastMissingSignature = ""
	if g.MaxJudgeRounds <= 0 {
		g.MaxJudgeRounds = core.DefaultMaxGoalJudgeRounds
	}

	if act.clearDeadline {
		g.DeadlineAt = 0
		g.TotalDurationMs = 0
		g.PeriodicIntervalMs = 0
		g.FiredMilestones = nil
	} else if act.hasTimeSpec && act.deadlineAt > 0 {
		g.DeadlineAt = act.deadlineAt
		g.TotalDurationMs = act.totalDurationMs
		// For relative-duration App Builder goals, anchor the budget when
		// execution actually activates so clarification time doesn't consume the build timer.
		if g.AppBuilder && act.totalDurationMs > 0 && strings.TrimSpace(act.timeSpec) != "" {
			if _, derr := core.ParseGoalDuration(act.timeSpec); derr == nil {
				g.DeadlineAt = nowMs + act.totalDurationMs
			}
		}
		g.FiredMilestones = nil
	}
	if g.AppBuilder && g.HasDeadline() && g.TotalDurationMs > 0 {
		_, g.PeriodicIntervalMs = core.ComputeAppBuilderGoalMilestones(g.DeadlineAt-g.TotalDurationMs, g.DeadlineAt, g.TotalDurationMs)
	} else if !g.HasDeadline() {
		g.PeriodicIntervalMs = 0
	}
	g.BumpRevision(nowMs)

	if err := a.persistGoalLocked(false); err != nil {
		return
	}
	a.armGoalTimers()

	var clarifyLines []string
	for _, qa := range act.clarifications {
		clarifyLines = append(clarifyLines, fmt.Sprintf("- %s: %s", strings.TrimSpace(qa.Question), strings.Join(qa.Answers, ", ")))
	}
	clarifySummary := strings.Join(clarifyLines, "\n")

	if act.isEdit {
		updatedReminder := core.FormatGoalUpdatedReminder(g, now, act.rawPrompt)
		if clarifySummary != "" {
			updatedReminder = appendSystemReminderNote(updatedReminder, "User clarifications:\n"+clarifySummary)
		}
		if a.state == stateRunning || a.state == stateAwaitAppr || a.state == stateAwaitQ {
			a.enqueueDeferredNotice(deferredNotice{
				kind: "goal",
				goal: goalDeferredNotice{
					kind:     "updated",
					text:     updatedReminder,
					dedupKey: fmt.Sprintf("updated:%d", g.Revision),
				},
			})
		} else if a.state == stateIdle {
			a.applyTurnOptionsAndSyncChildren(act.yolo, act.options)
			_ = a.startTurnWithMetaOpts(updatedReminder, act.attachmentIDs, act.model, map[string]string{"goal_delivery": "updated"}, false)
		}
		return
	}

	initReminder := core.FormatGoalActivationReminder(g, now, clarifySummary)
	if g.AppBuilder {
		initReminder = core.FormatAppBuilderGoalActivationReminder(g, now, clarifySummary, g.PeriodicIntervalMs)
	}
	if a.state == stateIdle {
		if t := instantTitle(act.rawPrompt); t != "" && needsAutoTitle(a.rec) && (a.rec.Title == "" || a.rec.Title == "New conversation") {
			a.rec.Title = t
			a.rec.TitleSource = "pending"
			if a.search != nil {
				_ = a.search.UpdateSessionMeta(a.id, a.rec.Title, a.rec.CWD, nowMs)
			}
			a.emit(map[string]any{"type": "session_renamed", "hostId": a.hostID(), "sessionId": a.id, "title": t, "auto": true})
		}
		a.markUserSeen()
		a.goalInitReminder = initReminder
		a.applyTurnOptionsAndSyncChildren(act.yolo, act.options)
		if err := a.startTurnWithMetaOpts(act.rawPrompt, act.attachmentIDs, act.model, nil, false); err != nil {
			a.goalInitReminder = ""
			a.emit(map[string]any{"type": "error", "hostId": a.hostID(), "sessionId": a.id, "message": err.Error()})
		}
	} else if a.state == stateRunning || a.state == stateAwaitAppr || a.state == stateAwaitQ {
		steerText := initReminder + "\n\n" + act.rawPrompt
		a.enqueueDeferredNotice(deferredNotice{
			kind: "goal",
			goal: goalDeferredNotice{
				kind:     "updated",
				text:     steerText,
				dedupKey: fmt.Sprintf("activate:%d", g.Revision),
			},
		})
	}
}

// ---- Conditional Main-Agent `goal` Tool Handler ----

func (a *sessionActor) onGoalTool(m goalToolReqMsg) {
	reply := func(resp tools.GoalToolResponse, errStr string) {
		if m.Reply == nil {
			return
		}
		select {
		case m.Reply <- goalToolRes{resp: resp, err: errStr}:
		default:
		}
	}
	if a.closing || a.persistErr != nil || a.rec == nil {
		reply(tools.GoalToolResponse{}, "session storage unavailable")
		return
	}
	if m.gen != 0 && m.gen != a.gen {
		reply(tools.GoalToolResponse{}, "stale turn")
		return
	}
	if isChildSession(a.rec) {
		reply(tools.GoalToolResponse{}, "goal tool is only available to the root session agent")
		return
	}
	g := a.rec.Goal
	if g == nil {
		reply(tools.GoalToolResponse{}, "no goal is active in this session")
		return
	}
	if g.PausedByHuman {
		reply(tools.GoalToolResponse{}, "goal was paused by the human operator; the model cannot resume, modify, or clear a human-paused goal")
		return
	}
	if !g.IsActive() {
		reply(tools.GoalToolResponse{}, fmt.Sprintf("goal is not active (current phase: %s)", g.Phase))
		return
	}

	a.touch()
	now := a.goalNow()
	nowMs := now.UnixMilli()
	op := strings.ToLower(strings.TrimSpace(m.req.Op))

	if (g.WrapUpRequested || a.goalInWrapUpTurn) && op != "get" {
		reply(tools.GoalToolResponse{}, "goal deadline has expired and forced final wrap-up is in progress; mutating goal ops are disabled — conclude with your final status report now")
		return
	}

	switch op {
	case "get":
		details := map[string]any{
			"op":                  "get",
			"phase":               g.Phase,
			"objective":           g.Objective,
			"completion_criteria": append([]string(nil), g.CompletionCriteria...),
			"notes":               g.Notes,
			"progress_notes":      append([]string(nil), g.ProgressNotes...),
			"judge_rounds":        g.JudgeRounds,
			"max_judge_rounds":    g.EffectiveMaxJudgeRounds(),
		}
		if g.HasDeadline() {
			details["deadline_at"] = time.UnixMilli(g.DeadlineAt).UTC().Format(time.RFC3339)
			details["remaining"] = core.FormatGoalRemaining(g.RemainingMs(nowMs))
			if g.AppBuilder && g.TotalDurationMs > 0 {
				elapsedMs := g.ElapsedMs(nowMs)
				pct := int((elapsedMs * 100) / g.TotalDurationMs)
				if pct < 0 {
					pct = 0
				}
				if pct > 100 {
					pct = 100
				}
				details["total_budget"] = core.FormatGoalRemaining(g.TotalDurationMs)
				details["elapsed"] = core.FormatGoalElapsed(elapsedMs)
				details["elapsed_pct"] = pct
				if g.PeriodicIntervalMs > 0 {
					details["periodic_interval"] = core.FormatGoalRemaining(g.PeriodicIntervalMs)
				}
			}
		}
		if len(g.JudgeHistory) > 0 {
			last := g.JudgeHistory[len(g.JudgeHistory)-1]
			details["latest_judge"] = map[string]any{
				"round":         last.Round,
				"verdict":       last.Verdict,
				"reason":        last.Reason,
				"feedback":      last.Feedback,
				"missing_items": append([]string(nil), last.MissingItems...),
			}
		}
		raw, _ := json.Marshal(details)
		reply(tools.GoalToolResponse{Text: string(raw), Details: details}, "")

	case "progress":
		note := truncateGoalText(m.req.Note, 400)
		if note == "" {
			reply(tools.GoalToolResponse{}, "goal op='progress' requires a non-empty note")
			return
		}
		g.ProgressNotes = append(g.ProgressNotes, note)
		if len(g.ProgressNotes) > core.MaxGoalProgressNotes {
			g.ProgressNotes = append([]string(nil), g.ProgressNotes[len(g.ProgressNotes)-core.MaxGoalProgressNotes:]...)
		}
		g.ConsecutiveBlockAttempts = 0
		g.BumpRevision(nowMs)
		if err := a.persistGoalLocked(false); err != nil {
			reply(tools.GoalToolResponse{}, err.Error())
			return
		}
		details := map[string]any{
			"op":             "progress",
			"phase":          g.Phase,
			"progress_count": len(g.ProgressNotes),
			"message":        "Progress checkpoint recorded.",
		}
		raw, _ := json.Marshal(details)
		reply(tools.GoalToolResponse{Text: string(raw), Details: details}, "")

	case "complete":
		summary := truncateGoalText(m.req.Summary, 1600)
		if summary == "" {
			reply(tools.GoalToolResponse{}, "goal op='complete' requires a non-empty summary")
			return
		}
		g.AgentClaimedComplete = true
		g.AgentCompleteSummary = summary
		g.AgentBlockedReason = ""
		g.AgentBlockedNeedsHuman = false
		g.ConsecutiveBlockAttempts = 0
		g.BumpRevision(nowMs)
		if err := a.persistGoalLocked(false); err != nil {
			reply(tools.GoalToolResponse{}, err.Error())
			return
		}
		details := map[string]any{
			"op":      "complete",
			"phase":   g.Phase,
			"message": "Completion assertion recorded. Conclude your turn with your final summary so the Goal Judge can verify all completion criteria.",
		}
		raw, _ := json.Marshal(details)
		reply(tools.GoalToolResponse{Text: string(raw), Details: details}, "")

	case "blocked":
		reason := truncateGoalText(m.req.Reason, 1200)
		if reason == "" {
			reply(tools.GoalToolResponse{}, "goal op='blocked' requires a non-empty reason")
			return
		}
		g.ConsecutiveBlockAttempts++
		g.BumpRevision(nowMs)
		// Mechanical anti-early-block guard: require at least 2 consecutive
		// block attempts unless the agent flags needs_human=true (missing
		// credentials, external access, or explicit human decision), which
		// still goes through Goal Judge confirmation.
		if !m.req.NeedsHuman && g.ConsecutiveBlockAttempts < 2 {
			_ = a.persistGoalLocked(false)
			msg := "Block assertion rejected on first attempt (1/2): try an alternative strategy, tool, or workaround before declaring the goal blocked. Re-invoke with needs_human=true only for genuine missing credentials/external access or human product decisions."
			details := map[string]any{
				"op":             "blocked",
				"phase":          g.Phase,
				"block_rejected": true,
				"attempt":        g.ConsecutiveBlockAttempts,
				"message":        msg,
			}
			raw, _ := json.Marshal(details)
			reply(tools.GoalToolResponse{Text: string(raw), Details: details, IsError: true}, "")
			return
		}
		g.AgentBlockedReason = reason
		g.AgentBlockedNeedsHuman = m.req.NeedsHuman
		g.AgentClaimedComplete = false
		g.AgentCompleteSummary = ""
		if err := a.persistGoalLocked(false); err != nil {
			reply(tools.GoalToolResponse{}, err.Error())
			return
		}
		details := map[string]any{
			"op":          "blocked",
			"phase":       g.Phase,
			"needs_human": m.req.NeedsHuman,
			"message":     "Blocker recorded for Goal Judge confirmation. End your turn with a concise explanation of what was attempted and what specifically blocks progress.",
		}
		raw, _ := json.Marshal(details)
		reply(tools.GoalToolResponse{Text: string(raw), Details: details}, "")

	default:
		reply(tools.GoalToolResponse{}, fmt.Sprintf("unsupported goal op %q", m.req.Op))
	}
}

// ---- Deadline Milestones & Hard Expiration ----

func (a *sessionActor) onGoalTimerFire(m goalTimerFireMsg) {
	if m.timerGen != a.goalTimerGen || a.closing || a.persistErr != nil {
		return
	}
	if !a.hasActiveGoal() || a.rec.Goal.WrapUpRequested || !a.rec.Goal.HasDeadline() {
		return
	}
	g := a.rec.Goal
	now := a.goalNow()
	nowMs := now.UnixMilli()

	if nowMs >= g.DeadlineAt {
		a.onGoalDeadlineExpired()
		return
	}

	due := core.CollectDueGoalMilestones(g, nowMs)
	if len(due) > 0 {
		for _, ms := range due {
			g.MarkMilestoneFired(ms.Key)
		}
		latest := due[len(due)-1]
		g.BumpRevision(nowMs)
		_ = a.persistGoalLocked(false)

		reminderText := core.FormatGoalMilestoneReminder(g, latest, now)
		if g.AppBuilder {
			reminderText = core.FormatAppBuilderGoalMilestoneReminder(g, latest, now)
		}
		if a.state == stateRunning || a.state == stateAwaitAppr || a.state == stateAwaitQ {
			a.enqueueDeferredNotice(deferredNotice{
				kind: "goal",
				goal: goalDeferredNotice{
					kind:     "milestone",
					text:     reminderText,
					dedupKey: "milestone:" + latest.Key,
				},
			})
		} else if a.state == stateIdle {
			swarmParked := false
			if a.swarms != nil {
				st := a.swarms.SwarmGoalStatus(a.id)
				swarmParked = st.HasSwarm && st.IsOpen && st.WorkingWorkers > 0
			}
			if (swarmParked && !latest.Urgent) || a.goalJudgeInFlight {
				// Early milestone while Coordinator is zero-token parked on active
				// workers, or while the Goal Judge is actively evaluating the turn:
				// queue passively so it rides the next natural wake or Judge continue.
				a.appendPendingGoalReminder(reminderText)
			} else {
				// Urgent milestone (or solo idle session): wake actively now.
				prompt := reminderText
				if prev := a.consumePendingGoalReminders(); prev != "" {
					prompt = prev + "\n\n" + prompt
				}
				_ = a.startTurnWithMetaOpts(prompt, nil, "", map[string]string{
					"goal_delivery":  "milestone",
					"goal_milestone": latest.Key,
				}, false)
			}
		}
	}

	a.armGoalTimers()
}

func (a *sessionActor) onGoalDeadlineExpired() {
	if a.closing || a.rec == nil || a.rec.Goal == nil || isChildSession(a.rec) {
		return
	}
	g := a.rec.Goal
	if g.PausedByHuman || g.WrapUpRequested || g.Phase == core.GoalPhaseTimeLimited || g.Phase == core.GoalPhaseComplete {
		return
	}
	a.clearGoalTimers()
	a.cancelGoalOp()
	a.goalPendingAct = nil
	a.goalPendingReminders = nil

	// If deadline hits during a goal clarification popup, close cleanly as time_limited.
	if a.state == stateAwaitQ && a.pending != nil && a.pending.goalClarify != nil {
		qid := a.pending.id
		a.clearPending()
		a.setState(stateIdle)
		a.emit(map[string]any{"type": "question_resolved", "hostId": a.hostID(), "sessionId": a.id, "questionId": qid})
		g.WrapUpRequested = true
		g.Phase = core.GoalPhaseTimeLimited
		g.BumpRevision(a.goalNow().UnixMilli())
		a.markGoalTerminalAttentionLocked(g.Phase)
		_ = a.persistGoalLocked(false)
		a.settleAppBuilderIfIdle(true, "", "")
		return
	}

	g.WrapUpRequested = true
	g.BumpRevision(a.goalNow().UnixMilli())
	_ = a.persistGoalLocked(false)
	a.goalPendingWrapUp = true

	opID := a.nextGoalOpID()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	a.goalOpCancel = cancel
	subagents := a.subagents
	swarms := a.swarms
	sid := a.id
	inbox := a.inbox
	done := a.done

	go func() {
		defer cancel()
		canceledSubagents := 0
		canceledWorkers := 0
		if subagents != nil {
			canceledSubagents = subagents.CancelAllSubagents(ctx, sid, true)
		}
		if swarms != nil {
			canceledWorkers = swarms.StopAllWorkersPreserveWorkspaces(ctx, sid, "goal_deadline_expired")
		}
		select {
		case inbox <- Envelope{
			SessionID: sid,
			Payload: goalWrapUpReadyMsg{
				opID:              opID,
				canceledSubagents: canceledSubagents,
				canceledWorkers:   canceledWorkers,
			},
		}:
		case <-done:
		}
	}()
}

func (a *sessionActor) onGoalWrapUpReady(m goalWrapUpReadyMsg) {
	if a.closing || !a.goalPendingWrapUp || m.opID != a.goalOpID {
		return
	}
	a.goalOpCancel = nil
	if a.rec == nil || a.rec.Goal == nil || a.rec.Goal.PausedByHuman {
		a.goalPendingWrapUp = false
		return
	}
	trace("goal.deadline.wrapup_ready", map[string]any{
		"sid":               a.id,
		"canceledSubagents": m.canceledSubagents,
		"canceledWorkers":   m.canceledWorkers,
		"state":             a.state,
	})
	if a.state == stateRunning || a.state == stateAwaitAppr || a.state == stateAwaitQ {
		a.doCancel("goal_deadline_expired")
		return
	}
	if a.state == stateIdle {
		a.launchGoalWrapUpTurn()
	}
}

func (a *sessionActor) launchGoalWrapUpTurn() {
	a.goalPendingWrapUp = false
	if a.closing || a.persistErr != nil || a.rec == nil || a.rec.Goal == nil || a.rec.Goal.PausedByHuman {
		return
	}
	directive := core.FormatGoalWrapUpDirective(a.rec.Goal, a.goalNow())
	if a.rec.Goal.AppBuilder {
		directive = core.FormatAppBuilderGoalWrapUpDirective(a.rec.Goal, a.goalNow())
	}
	a.goalInWrapUpTurn = true
	if err := a.startTurnWithMetaOpts(directive, nil, "", map[string]string{"goal_delivery": "wrap_up"}, false); err != nil {
		a.goalInWrapUpTurn = false
		g := a.rec.Goal
		g.Phase = core.GoalPhaseTimeLimited
		g.WrapUpRequested = true
		g.BumpRevision(a.goalNow().UnixMilli())
		a.markGoalTerminalAttentionLocked(g.Phase)
		_ = a.persistGoalLocked(false)
		a.settleAppBuilderIfIdle(false, "", err.Error())
	}
}

// ---- Turn Completion Hook & Goal Judge ----

func (a *sessionActor) onGoalTurnFinished(ok bool, cancelReason, turnErr string) {
	crashLockout := a.pendingGoalCrashLockout
	a.pendingGoalCrashLockout = nil
	if a.closing || a.persistErr != nil || a.rec == nil || isChildSession(a.rec) || a.rec.Goal == nil {
		a.goalInWrapUpTurn = false
		a.goalPendingWrapUp = false
		return
	}
	g := a.rec.Goal

	// 1. Forced deadline wrap-up turn just completed -> transition cleanly to
	//    time_limited (NEVER complete!) and DO NOT invoke the Judge.
	if a.goalInWrapUpTurn {
		a.goalInWrapUpTurn = false
		a.clearGoalTimers()
		a.goalPendingReminders = nil
		if !g.PausedByHuman {
			g.Phase = core.GoalPhaseTimeLimited
			g.WrapUpRequested = true
			g.BumpRevision(a.goalNow().UnixMilli())
			a.markGoalTerminalAttentionLocked(g.Phase)
			_ = a.persistGoalLocked(false)
		}
		return
	}

	// 2. Deadline expired while a turn was running -> launch mandatory wrap-up turn now.
	if a.goalPendingWrapUp {
		if a.state == stateIdle {
			a.launchGoalWrapUpTurn()
		}
		return
	}

	// 2b. WAL-resumed Goal turn hit an outcomeUnknown crash lockout -> close out
	//     the dead scope cleanly and relaunch in a fresh executionScope.
	if crashLockout != nil && crashLockout.lockedOut && g.IsActive() && !g.WrapUpRequested && a.state == stateIdle {
		if g.HasDeadline() && a.goalNow().UnixMilli() >= g.DeadlineAt {
			a.onGoalDeadlineExpired()
			return
		}
		a.armGoalTimers()
		a.launchGoalCrashRecoveryTurn(crashLockout)
		return
	}

	// 3. Only judge active, non-paused, non-wrapping goals when back at idle.
	if !g.IsActive() || g.WrapUpRequested {
		return
	}
	if a.state != stateIdle {
		return
	}
	// Manual /compact turns do not trigger Goal Judge.
	if a.lastTurnCompact {
		return
	}
	if !ok {
		// Human cancellation already paused the goal (if reason=="user");
		// provider/transport errors must not blindly loop the Judge.
		return
	}

	// Check if deadline already expired while this turn was finishing.
	if g.HasDeadline() && a.goalNow().UnixMilli() >= g.DeadlineAt {
		a.onGoalDeadlineExpired()
		return
	}

	// 4. CRITICAL SWARM PARKING CHECK:
	//    If this root session owns an open Swarm and any non-killed, non-observer
	//    worker is actively working (or has a pending wake), the Coordinator is
	//    performing normal zero-token Swarm parking -> DO NOT invoke the Judge!
	swarmSummary := ""
	if a.swarms != nil {
		st := a.swarms.SwarmGoalStatus(a.id)
		if st.HasSwarm {
			swarmSummary = st.WorkerSummary
			if st.IsOpen && st.WorkingWorkers > 0 {
				trace("goal.judge.skip_swarm_working", map[string]any{
					"sid":            a.id,
					"workingWorkers": st.WorkingWorkers,
				})
				a.armGoalTimers()
				return
			}
		}
	}

	// 5. Similarly skip Judge if non-server background tasks or running subagents
	//    are still executing and the agent did not explicitly assert complete/blocked.
	explicitAssertion := g.AgentClaimedComplete || strings.TrimSpace(g.AgentBlockedReason) != ""
	if !explicitAssertion {
		if len(runningBgTasks(a.rec.BgTasks)) > 0 {
			trace("goal.judge.skip_bg_running", map[string]any{"sid": a.id})
			a.armGoalTimers()
			return
		}
		if a.subagents != nil {
			if rollup := a.subagents.RollupForParent(a.id); rollup != nil && rollup.Running > 0 {
				trace("goal.judge.skip_subagents_running", map[string]any{"sid": a.id, "running": rollup.Running})
				a.armGoalTimers()
				return
			}
		}
	}

	// 6. Launch isolated read-only Goal Judge off-actor.
	a.startGoalJudgeLocked(swarmSummary)
}

func (a *sessionActor) startGoalJudgeLocked(swarmSummary string) {
	g := a.rec.Goal
	if g == nil || !g.IsActive() {
		return
	}
	a.cancelGoalOp()
	opID := a.nextGoalOpID()
	a.goalJudgeInFlight = true

	goalSnap := g.Clone()
	metrics := computeGoalTurnMetrics(a.rec, g.LastJudgeMsgIdx, swarmSummary)
	agentSummary := extractMainAgentClosingSummary(a.rec)
	nextJudgeMsgIdx := a.rec.globalMsgCount()

	var cfg *DaemonConfig
	if a.supCfg != nil {
		cfg = a.supCfg.load()
	}
	modelID := a.rec.Model
	if modelID == "" && cfg != nil {
		modelID = defaultGoalModel(cfg)
	}
	accessMode := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
	rules := a.effectivePermissionRules()
	var extraRO []string
	if mcpDir := a.mcpCacheDir(); mcpDir != "" {
		extraRO = append(extraRO, mcpDir)
	}
	if pdfDir := a.pdfCacheDir(); pdfDir != "" {
		extraRO = append(extraRO, pdfDir)
	}
	var redactText func(string) string
	var redactToolResult func(core.ToolResult) core.ToolResult
	if a.secrets != nil {
		redactText = a.secrets.RedactText
		redactToolResult = a.secrets.RedactToolResult
		agentSummary = a.secrets.RedactText(agentSummary)
	}
	sensitiveReadPol, shellPipePol := a.guardPolicies()
	now := a.goalNow()
	nowMs := now.UnixMilli()
	isAppBuilder := isAppBuilderRecord(a.rec)
	var elapsedMs, remainingMs, totalDurationMs int64
	if goalSnap.HasDeadline() && goalSnap.TotalDurationMs > 0 {
		totalDurationMs = goalSnap.TotalDurationMs
		remainingMs = goalSnap.RemainingMs(nowMs)
		elapsedMs = goalSnap.ElapsedMs(nowMs)
	}
	appDeployed := false
	if isAppBuilder && a.rec.AppID != "" && a.appsSup != nil {
		if appRec, err := a.appsSup.store.LoadApp(a.rec.AppID); err == nil && appRec != nil {
			if appRec.Phase == apps.PhaseReady && strings.TrimSpace(appRec.BuildHash) != "" {
				appDeployed = true
				if appDir, derr := a.appsSup.store.AppDir(a.rec.AppID); derr != nil {
					appDeployed = false
				} else if curHash, herr := computeAppBuildHash(appDir); herr != nil || curHash == "" || curHash != appRec.BuildHash {
					appDeployed = false
				}
			}
		}
	}
	judgeIn := goalJudgeInput{
		Goal:                         goalSnap,
		AgentSummary:                 agentSummary,
		Metrics:                      metrics,
		CWD:                          a.rec.CWD,
		BrainDir:                     a.brainDir(),
		SwarmScratchDir:              a.passiveSwarmScratchDir(),
		AccessMode:                   accessMode,
		EffectiveRules:               rules,
		ExtraRO:                      extraRO,
		SensitiveDaemonReadPolicy:    sensitiveReadPol,
		ShellPipeToInterpreterPolicy: shellPipePol,
		Now:                          now,
		RedactText:                   redactText,
		RedactToolResult:             redactToolResult,
		IsAppBuilder:                 isAppBuilder,
		ElapsedMs:                    elapsedMs,
		RemainingMs:                  remainingMs,
		TotalDurationMs:              totalDurationMs,
		AppDeployed:                  appDeployed,
	}

	ctx, cancel := context.WithCancel(context.Background())
	a.goalOpCancel = cancel
	sid := a.id
	inbox := a.inbox
	done := a.done
	clientFn := a.goalClientFn
	goalRev := goalSnap.Revision

	go func() {
		defer cancel()
		client, modelInfo, resolvedModel := a.resolveGoalProvider(ctx, cfg, clientFn, modelID)
		if isAppBuilder && judgeIn.ResolveInspectProvider == nil && client != nil {
			c, m, id := client, modelInfo, resolvedModel
			judgeIn.ResolveInspectProvider = func() (provider.Client, provider.Model, string) {
				return c, m, id
			}
		}
		verdict, err := runGoalJudge(ctx, client, modelInfo, resolvedModel, sid, judgeIn)
		if ctx.Err() != nil {
			return
		}
		errStr := ""
		if err != nil {
			errStr = err.Error()
		}
		select {
		case inbox <- Envelope{
			SessionID: sid,
			Payload: goalJudgeResultMsg{
				opID:            opID,
				goalRevision:    goalRev,
				verdict:         verdict,
				err:             errStr,
				turnMetrics:     metrics,
				nextJudgeMsgIdx: nextJudgeMsgIdx,
			},
		}:
		case <-done:
		}
	}()
}

func (a *sessionActor) onGoalJudgeResult(m goalJudgeResultMsg) {
	if m.opID != a.goalOpID {
		return // stale/cancelled judge run
	}
	a.goalOpCancel = nil
	a.goalJudgeInFlight = false

	if a.closing || a.persistErr != nil || a.rec == nil || a.rec.Goal == nil {
		return
	}
	g := a.rec.Goal
	if !g.IsActive() || g.WrapUpRequested || a.state != stateIdle {
		return
	}
	if err := g.CheckRevision(m.goalRevision); err != nil {
		return // goal was edited/mutated concurrently
	}

	now := a.goalNow()
	nowMs := now.UnixMilli()
	if g.HasDeadline() && nowMs >= g.DeadlineAt {
		a.onGoalDeadlineExpired()
		return
	}

	g.JudgeRounds++
	rec := m.verdict.Clone()
	rec.Round = g.JudgeRounds
	if rec.At == 0 {
		rec.At = nowMs
	}
	if rec.Verdict == "" {
		rec.Verdict = "continue"
	}

	g.JudgeHistory = append(g.JudgeHistory, rec)
	if len(g.JudgeHistory) > core.MaxGoalJudgeHistory {
		g.JudgeHistory = append([]core.GoalJudgeRecord(nil), g.JudgeHistory[len(g.JudgeHistory)-core.MaxGoalJudgeHistory:]...)
	}
	g.LastJudgeMsgIdx = m.nextJudgeMsgIdx
	g.AgentClaimedComplete = false
	g.AgentCompleteSummary = ""
	g.AgentBlockedReason = ""
	g.AgentBlockedNeedsHuman = false
	g.BumpRevision(nowMs)

	trace("goal.judge.verdict", map[string]any{
		"sid":     a.id,
		"round":   rec.Round,
		"verdict": rec.Verdict,
		"reason":  rec.Reason,
		"stall":   g.StallRounds,
	})

	switch rec.Verdict {
	case "complete":
		g.Phase = core.GoalPhaseComplete
		g.StallRounds = 0
		a.clearGoalTimers()
		a.goalPendingReminders = nil
		a.markGoalTerminalAttentionLocked(g.Phase)
		_ = a.persistGoalLocked(false)
		a.settleAppBuilderIfIdle(true, "", "")
		return

	case "wait":
		_ = a.persistGoalLocked(false)
		a.armGoalTimers()
		return

	case "blocked":
		g.Phase = core.GoalPhaseBlocked
		a.clearGoalTimers()
		a.goalPendingReminders = nil
		a.markGoalTerminalAttentionLocked(g.Phase)
		_ = a.persistGoalLocked(false)
		a.emit(map[string]any{
			"type":      "system_notice",
			"hostId":    a.hostID(),
			"sessionId": a.id,
			"text":      fmt.Sprintf("Goal blocked (Judge round %d): %s", rec.Round, strings.TrimSpace(rec.Reason)),
		})
		a.settleAppBuilderIfIdle(false, "", strings.TrimSpace(rec.Reason))
		return

	default: // "continue"
		curActivityHash := m.turnMetrics.ActivityHash
		curMissingSig := normalizeMissingSignature(rec.MissingItems, rec.Reason)

		madeProgress := false
		switch {
		case m.turnMetrics.HadMutatingProgress && (curActivityHash == "" || curActivityHash != g.LastActivityHash):
			madeProgress = true
		case m.turnMetrics.ToolCallsCount > 0 && curActivityHash != "" && curActivityHash != g.LastActivityHash:
			madeProgress = true
		case g.LastMissingSignature != "" && curMissingSig != "" && curMissingSig != g.LastMissingSignature && m.turnMetrics.ToolCallsCount > 0:
			madeProgress = true
		}

		if madeProgress {
			g.StallRounds = 0
		} else {
			g.StallRounds++
		}
		g.LastActivityHash = curActivityHash
		g.LastMissingSignature = curMissingSig

		maxRounds := g.EffectiveMaxJudgeRounds()
		if g.StallRounds >= core.DefaultGoalStallThreshold || g.JudgeRounds >= maxRounds {
			g.Phase = core.GoalPhaseBlocked
			a.clearGoalTimers()
			a.goalPendingReminders = nil
			g.BumpRevision(nowMs)
			a.markGoalTerminalAttentionLocked(g.Phase)
			_ = a.persistGoalLocked(false)
			var reason string
			if g.StallRounds >= core.DefaultGoalStallThreshold {
				reason = fmt.Sprintf(
					"Goal stopped as blocked after %d consecutive zero-progress Judge rounds (round %d). Latest Judge reason: %s. Latest agent summary: %s",
					g.StallRounds, rec.Round, strings.TrimSpace(rec.Reason), truncateGoalText(rec.AgentSummary, 300),
				)
			} else {
				reason = fmt.Sprintf(
					"Goal reached the maximum Judge round limit (%d/%d). Latest Judge reason: %s",
					g.JudgeRounds, maxRounds, strings.TrimSpace(rec.Reason),
				)
			}
			a.emit(map[string]any{
				"type":      "system_notice",
				"hostId":    a.hostID(),
				"sessionId": a.id,
				"text":      reason,
			})
			a.settleAppBuilderIfIdle(false, "", reason)
			return
		}

		_ = a.persistGoalLocked(false)
		a.armGoalTimers()

		feedback := core.FormatGoalJudgeFeedback(g, rec)
		if prev := a.consumePendingGoalReminders(); prev != "" {
			feedback = prev + "\n\n" + feedback
		}
		_ = a.startTurnWithMetaOpts(feedback, nil, "", map[string]string{
			"goal_delivery": "judge_continue",
			"goal_round":    fmt.Sprintf("%d", rec.Round),
		}, false)
	}
}

// ---- Crash Auto-Recovery & Post-Compaction 1-Shot Re-Anchor ----

// onGoalBootRecover executes crash auto-recovery for an active, non-human-paused
// goal on daemon boot / cold spawn. Human pause priority is absolute: if
// PausedByHuman == true or Phase != "active", it does nothing.
func (a *sessionActor) onGoalBootRecover(m goalBootRecoverMsg) {
	if a.closing || a.persistErr != nil || a.rec == nil || isChildSession(a.rec) {
		return
	}
	g := a.rec.Goal
	if g == nil || g.PausedByHuman || g.Phase != core.GoalPhaseActive {
		return
	}
	now := a.goalNow()
	nowMs := now.UnixMilli()

	// If deadline already elapsed while the daemon was offline, trigger wrap-up cleanly.
	if g.HasDeadline() && nowMs >= g.DeadlineAt {
		trace("goal.recover.expired_offline", map[string]any{"sid": a.id, "goalId": g.ID})
		a.onGoalDeadlineExpired()
		return
	}

	// Re-arm proportional milestone & deadline timers from persisted DeadlineAt.
	a.armGoalTimers()
	trace("goal.recover.armed", map[string]any{"sid": a.id, "goalId": g.ID, "state": a.state})

	// If a WAL already resumed the running turn, timers are armed and we're done.
	if a.state != stateIdle {
		return
	}
	crashedMidTool := m.crashLockout != nil && m.crashLockout.lockedOut
	if !crashedMidTool {
		// If adopted live runners or active Swarm workers are already running, stay
		// parked cleanly and let their completion wake the session.
		if len(runningBgTasks(a.rec.BgTasks)) > 0 {
			return
		}
		if a.swarms != nil {
			st := a.swarms.SwarmGoalStatus(a.id)
			if st.HasSwarm && st.IsOpen && st.WorkingWorkers > 0 {
				return
			}
		}
	}

	a.launchGoalCrashRecoveryTurn(m.crashLockout)
}

func (a *sessionActor) launchGoalCrashRecoveryTurn(lockout *goalCrashLockoutInfo) {
	if a.closing || a.persistErr != nil || a.rec == nil || isChildSession(a.rec) || a.state != stateIdle {
		return
	}
	g := a.rec.Goal
	if g == nil || !g.IsActive() || g.WrapUpRequested {
		return
	}
	now := a.goalNow()
	recoverPrompt := core.FormatGoalPostCompactionReminder(g, now)
	recoverPrompt = strings.Replace(recoverPrompt, "[Goal Re-Anchor After Context Compaction]", "[Goal Auto-Recovery After Daemon Restart]", 1)
	if lockout != nil && lockout.lockedOut {
		note := "The daemon crashed and restarted mid-tool execution; the interrupted turn was closed cleanly and a fresh turn with a new execution scope has been opened."
		if len(lockout.partialLogs) > 0 {
			note += fmt.Sprintf(" Partial output log(s) from before the crash: %s.", strings.Join(lockout.partialLogs, ", "))
		}
		note += " Verify current workspace state (and read the partial log if relevant) before repeating any side effects, then continue cleanly toward all remaining completion criteria."
		recoverPrompt = appendSystemReminderNote(recoverPrompt, note)
	} else {
		recoverPrompt = appendSystemReminderNote(recoverPrompt, "The daemon restarted while this Goal was active. Inspect current workspace state and resume progress toward all remaining completion criteria.")
	}
	_ = a.startTurnWithMetaOpts(recoverPrompt, nil, "", map[string]string{"goal_delivery": "boot_recover"}, false)
}

func (a *sessionActor) onGoalCompactionReanchor(m goalCompactionReanchorMsg) {
	reply := func(rem string) {
		if m.Reply == nil {
			return
		}
		select {
		case m.Reply <- goalCompactionReanchorResult{Reminder: rem}:
		default:
		}
	}
	if a.closing || a.persistErr != nil || a.rec == nil || isChildSession(a.rec) {
		reply("")
		return
	}
	if m.gen != 0 && m.gen != a.gen {
		reply("")
		return
	}
	g := a.rec.Goal
	if g == nil || !g.IsActive() || g.WrapUpRequested {
		reply("")
		return
	}
	if m.CompactionRev <= 0 || m.CompactionRev <= g.LastCompactionRev {
		reply("")
		return
	}
	g.LastCompactionRev = m.CompactionRev
	g.BumpRevision(a.goalNow().UnixMilli())
	_ = a.saveOrAppend(walEvent{Type: walTypeGoal, Goal: g.Clone()})
	reply(core.FormatGoalPostCompactionReminder(g, a.goalNow()))
}
