package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	swarmMaxStallAlerts   = 3
	swarmStallRepeatTicks = 3
)

// swarmStallTickInterval controls the deterministic host stall monitor cadence.
// Overridable in tests.
var swarmStallTickInterval = 60 * time.Second

// swarmLeaseTTL bounds how long a running turn lease remains valid without progress
// before the host monitor recovers it via lease_epoch fencing. Overridable in tests.
var swarmLeaseTTL = 15 * time.Minute

// swarmLeaseProgressInterval throttles in-RAM progress heartbeats from
// sessionActor to swarmActor during active turns. Overridable in tests.
var swarmLeaseProgressInterval = 20 * time.Second

// runStallCheck performs one deterministic host stall evaluation inside the
// swarmActor goroutine (zero LLM tokens while healthy!).
func (a *swarmActor) runStallCheck(now time.Time) {
	if a.closing {
		return
	}
	// 1. Recover expired leases directly (fences stale executors via lease_epoch).
	a.recoverExpiredLeasesLocked(now)

	// 2. Refresh active background tasks for every live member so long-running
	//    non-daemon bgSup commands keep workers immune from false stall alerts.
	bgChanged := a.refreshActiveBgLocked()
	if bgChanged {
		a.persistStateLocked()
		a.emitRosterUpdateLocked()
	}

	// 3. Dormancy check: closed swarm or no live non-observer workers.
	if a.state.Phase == swarmPhaseClosed {
		return
	}
	liveWorkers := 0
	for _, m := range a.state.Members {
		if m == nil || m.Killed || m.Role == swarmRoleCoordinator || isSwarmObserverRoleOrName(m.Role, m.Name) {
			continue
		}
		liveWorkers++
	}
	if liveWorkers == 0 {
		return
	}

	// 4. Never trigger while waiting on human user (replyAsk or pending approval).
	if strings.TrimSpace(a.state.ReplyAsk) != "" {
		return
	}
	for _, m := range a.state.Members {
		if m == nil || m.Killed || isSwarmObserverRoleOrName(m.Role, m.Name) {
			continue
		}
		if m.HasPendingApproval {
			return
		}
		if m.RunState == swarmRunWorking || m.ActiveBgCount > 0 {
			// Healthy active progress: auto-resolve any stale banner.
			a.resolveStallBannerLocked()
			return
		}
	}

	// Reset stall alert counters whenever board head moved forward since last stall.
	head := a.headSeqLocked()
	if head == 0 {
		return
	}
	if a.state.StallMonitor.LastBoardHead != head {
		// Check if the newest message was authored by a non-monitor member.
		last := a.board[len(a.board)-1]
		if last.Agent != swarmRoleMonitor && last.Kind != swarmMsgKindControl {
			a.state.StallMonitor = swarmStallMonitorState{LastBoardHead: head}
		}
	}

	// Cap at 3 alerts per stall episode until the board advances.
	if a.state.StallMonitor.AlertCount >= swarmMaxStallAlerts {
		return
	}

	// 5. Deterministic diagnosis: inspect the board for unanswered @mentions,
	//    unread coordinator results, or idle deadlock.
	diag := a.diagnoseStallLocked()
	if diag.key == "" {
		return
	}
	// Deduplicate consecutive identical alerts (only repeat after 3 ticks).
	if a.state.StallMonitor.LastAlertKey == diag.key {
		a.state.StallMonitor.TicksSinceAlert++
		if a.state.StallMonitor.TicksSinceAlert < swarmStallRepeatTicks {
			a.persistStateLocked()
			return
		}
	}

	// Emit single deterministic [stall] board post as "monitor".
	post, err := a.appendBoardLocked(swarmRoleMonitor, "main", swarmMsgKindPost, diag.text, "", nil)
	if err != nil {
		return
	}
	if diag.isReping {
		a.state.StallMonitor.RepingedKey = diag.repingKey
		a.state.StallMonitor.RepingedSeq = post.Seq
	}
	a.state.StallMonitor.LastAlertKey = diag.key
	a.state.StallMonitor.AlertCount++
	a.state.StallMonitor.TicksSinceAlert = 0
	a.state.StallMonitor.LastBoardHead = post.Seq

	banner := &SwarmStallAlert{
		Seq:      post.Seq,
		Agent:    swarmRoleMonitor,
		Target:   diag.target,
		Text:     diag.text,
		Time:     post.Time,
		Resolved: false,
	}
	a.state.StallBanner = banner
	a.persistStateLocked()
	a.publishRollup()
	a.emit(map[string]any{
		"type":        "swarm_stall",
		"hostId":      a.sup.host(),
		"sessionId":   a.state.CoordinatorSessionID,
		"swarmId":     a.state.SwarmID,
		"stallBanner": banner,
	})
	a.flushPendingWakesLocked()
}

type stallDiagnosis struct {
	key       string
	target    string
	text      string
	isReping  bool
	repingKey string
}

func (a *swarmActor) diagnoseStallLocked() stallDiagnosis {
	// Walk backwards over non-control, non-monitor posts to find the most recent
	// unanswered @mention of a live worker (judged strictly by LastPostSeq < post.Seq).
	for i := len(a.board) - 1; i >= 0; i-- {
		p := a.board[i]
		if p.Kind == swarmMsgKindControl || isSwarmObserverRoleOrName("", p.Agent) {
			continue
		}
		pm := parseBoardMentions(p.Text, a.state.Members)
		var candidates []string
		for _, targetName := range pm.Members {
			if strings.EqualFold(targetName, p.Agent) {
				continue
			}
			m := a.state.Members[targetName]
			if m == nil || m.Killed || m.Role == swarmRoleCoordinator || isSwarmObserverRoleOrName(m.Role, m.Name) {
				continue
			}
			if m.LastPostSeq < p.Seq {
				candidates = append(candidates, m.Name)
			}
		}
		sort.Strings(candidates)
		if len(candidates) > 0 {
			target := candidates[0]
			repingKey := fmt.Sprintf("mention:%s:%d", target, p.Seq)
			if a.state.StallMonitor.RepingedKey != repingKey {
				// 1st alert: single re-ping directly to the unanswered target.
				return stallDiagnosis{
					key:       "reping:" + repingKey,
					target:    target,
					text:      fmt.Sprintf("@%s [stall] #%d is for you — please read the board and respond.", target, p.Seq),
					isReping:  true,
					repingKey: repingKey,
				}
			}
			// 2nd+ alert: escalate to @coordinator citing both original #seq and re-ping #seq.
			reason := "no response"
			if tm := a.state.Members[target]; tm != nil && tm.LastErrorKind == "quota" {
				reason = "quota/rate-limit error (switch model via swarm{action:\"model\"})"
			} else if tm := a.state.Members[target]; tm != nil && tm.LastError != "" {
				reason = "error: " + strings.TrimSpace(tm.LastError)
			}
			return stallDiagnosis{
				key:    fmt.Sprintf("escalate:%s:%d", target, p.Seq),
				target: swarmRoleCoordinator,
				text:   fmt.Sprintf("@coordinator [stall] @%s has not responded to #%d (re-pinged in #%d): %s.", target, p.Seq, a.state.StallMonitor.RepingedSeq, reason),
			}
		}
		// If the newest team post mentions @coordinator and coordinator hasn't posted after it:
		coord := a.state.Members[swarmRoleCoordinator]
		if coord != nil && postDirectlyTargetsMember(a.board, p, coord, a.state.Members) && coord.LastPostSeq < p.Seq {
			return stallDiagnosis{
				key:    fmt.Sprintf("coord-unread:%d", p.Seq),
				target: swarmRoleCoordinator,
				text:   fmt.Sprintf("@coordinator [stall] #%d from @%s awaits coordinator action.", p.Seq, p.Agent),
			}
		}
		break
	}

	// Fallback: all live members are waiting/stopped with no unanswered mention.
	head := a.headSeqLocked()
	return stallDiagnosis{
		key:    fmt.Sprintf("idle:%d", head),
		target: swarmRoleCoordinator,
		text:   fmt.Sprintf("@coordinator [stall] all live workers are idle with no active work since #%d; assign next work or post [done].", head),
	}
}

func (a *swarmActor) resolveStallBannerLocked() {
	if a.state.StallBanner == nil || a.state.StallBanner.Resolved {
		return
	}
	a.state.StallBanner = nil
	a.persistStateLocked()
	a.publishRollup()
	a.emit(map[string]any{
		"type":        "swarm_stall",
		"hostId":      a.sup.host(),
		"sessionId":   a.state.CoordinatorSessionID,
		"swarmId":     a.state.SwarmID,
		"stallBanner": nil,
	})
}

func (a *swarmActor) recoverExpiredLeasesLocked(now time.Time) bool {
	nowMs := now.UnixMilli()
	changed := false
	for _, m := range a.state.Members {
		if m == nil || m.Killed || m.RunState != swarmRunWorking {
			continue
		}
		if m.LeaseUntil <= 0 || nowMs < m.LeaseUntil {
			continue
		}
		// Never expire or fence a member whose sessionActor is genuinely alive
		// and actively running a turn (e.g. long build, foreground tool, slow
		// provider call, or pending approval). Extend LeaseUntil in RAM only.
		if a.sup != nil && a.sup.IsSessionTurnRunning(m.ConversationID) {
			m.LeaseUntil = now.Add(swarmLeaseTTL).UnixMilli()
			continue
		}
		// Genuinely orphaned/crashed turn (sessionActor idle, quarantined, or
		// dead with lost OnMemberTurnFinished): fence old executor by bumping
		// LeaseEpoch and clear active turn state so pending wakes can recover.
		m.LeaseEpoch++
		m.LeaseUntil = 0
		m.RunState = swarmRunWaiting
		m.TurnOwnPostSeq = 0
		m.TurnWaitRequested = false
		if m.WakeMode == swarmWakeWorking {
			m.WakeMode = swarmWakeMentions
		}
		delete(a.busyDeferred, m.Name)
		delete(a.parkingLease, m.Name)
		delete(a.wakeBackoff, m.Name)
		changed = true
	}
	if changed {
		a.persistStateLocked()
		a.emitRosterUpdateLocked()
		a.flushPendingWakesLocked()
	}
	return changed
}
