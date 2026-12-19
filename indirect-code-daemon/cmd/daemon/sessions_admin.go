package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/searchindex"
	"indirect/indirect-code-daemon/packages/skills"
)

// sessionsAdmin implements create/delete/rename/pin + summaries + purge.
// All disk scans are cheap (O(1) v2 meta.json or legacy meta-tail only, no message hydration).

func listSessionSummaries(dataDir string) []SessionSummary {
	st := newDiskStore(dataDir)
	ids := st.listSessionIDs()
	if len(ids) == 0 {
		return nil
	}
	out := make([]SessionSummary, 0, len(ids))
	for _, id := range ids {
		meta, err := st.readMeta(id)
		if err != nil || meta.ID == "" || meta.ID != id {
			continue
		}
		if isChildSessionKind(meta.SessionKind) {
			continue
		}
		out = append(out, summaryFromMeta(meta))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt > out[j].UpdatedAt })
	return out
}

func summaryFromMeta(meta metaLine) SessionSummary {
	var lastTurnStartedAt, lastTurnEndedAt int64
	if meta.Turn != nil {
		lastTurnStartedAt = meta.Turn.StartedAt
		lastTurnEndedAt = meta.Turn.EndedAt
	}
	opts := meta.Options
	opts.Access = effectiveSessionAccess(opts.Access, meta.Jailed)
	kind := ""
	if isChildSessionKind(meta.SessionKind) || isHarnessAssistantSession(meta.SessionKind) {
		kind = meta.SessionKind
	}
	return SessionSummary{ID: meta.ID, CWD: resolvePath(meta.CWD), Title: meta.Title,
		Model: meta.Model, Status: meta.Status, Pinned: meta.Pinned,
		CreatedAt: meta.CreatedAt, UpdatedAt: meta.UpdatedAt,
		LastTurnStartedAt: lastTurnStartedAt,
		LastTurnEndedAt:   lastTurnEndedAt,
		TodosOpen:         meta.TodosOpen, Options: &opts,
		Skills:          cloneSkillsMap(meta.Skills),
		ApprovalMode:    skillsApprovalModeFor(meta.Skills, meta.Options.Mode),
		SessionGrants:   append([]tools.PermissionRule(nil), meta.SessionGrants...),
		AttentionSeq:    meta.AttentionSeq,
		SeenSeq:         meta.SeenSeq,
		AttentionKind:   meta.AttentionKind,
		Kind:            kind,
		ParentSessionID: meta.ParentSessionID,
		Goal:            goalSummaryFromState(meta.Goal)}
}

func sessionListItem(s SessionSummary) map[string]any {
	item := map[string]any{
		"id": s.ID, "cwd": s.CWD, "title": s.Title, "model": s.Model,
		"status": s.Status, "pinned": s.Pinned,
		"createdAt": s.CreatedAt, "updatedAt": s.UpdatedAt,
		"lastTurnStartedAt": s.LastTurnStartedAt,
		"lastTurnEndedAt":   s.LastTurnEndedAt,
		"todosOpen":         s.TodosOpen, "options": s.Options,
		// Skill selection + resolved approval mode ride the mirror summary:
		// the web client re-applies them on every list refresh/selection,
		// and a missing key would reset the picker to its default primary.
		"skills":        skillsPayload(s.Skills),
		"approvalMode":  s.ApprovalMode,
		"attentionSeq":  s.AttentionSeq,
		"seenSeq":       s.SeenSeq,
		"attentionKind": s.AttentionKind,
	}
	if len(s.SessionGrants) > 0 {
		item["sessionGrants"] = s.SessionGrants
	}
	if s.Kind != "" && s.Kind != SessionKindMain {
		item["kind"] = s.Kind
	}
	if s.ParentSessionID != "" {
		item["parentSessionId"] = s.ParentSessionID
	}
	if s.SubagentCount != nil {
		item["subagentCount"] = s.SubagentCount
	}
	if s.SwarmSummary != nil {
		item["swarmSummary"] = s.SwarmSummary
	}
	if s.Goal != nil {
		item["goal"] = s.Goal
	}
	return item
}

// sessionAdmin bundles the callbacks a WS dispatcher needs: route to the
// session supervisor, purge, bg access, config, emit.
type sessionAdmin struct {
	dataDir   string
	route     func(id string, forRead bool) spawnResult
	purge     func(id string) error
	bg        *bgSupervisor
	subagents *subagentSupervisor
	swarms    *swarmSupervisor
	cfg       *configCell
	emit      func(any)
	onEvent   func(string)
	search    *searchindex.Engine
}

func (a *sessionAdmin) host() string {
	if a.cfg != nil {
		if cfg := a.cfg.load(); cfg != nil {
			return cfg.HostID
		}
	}
	return ""
}

// sendBounded enqueues a supervisor envelope with a bounded retry: the
// bg loop drains its inbox continuously, so a full inbox resolves quickly,
// but a single timed-out send must never silently skip a state change
// (a dropped drop-notices would let a late notice resurrect a deleted
// session; a dropped cancel would leak a running job).
func (a *sessionAdmin) sendBounded(env Envelope, timeout time.Duration) bool {
	if a.bg == nil {
		return false
	}
	deadline := time.Now().Add(timeout)
	for {
		select {
		case a.bg.inbox <- env:
			return true
		default:
		}
		if time.Now().After(deadline) {
			trace("admin.bg.send.lost", map[string]any{"payload": fmt.Sprintf("%T", env.Payload)})
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// purgeSession stops bg jobs, drops the resident actor, deletes disk state.
func (a *sessionAdmin) purgeSession(id string) error {
	if !validSessionID(id) {
		return fmt.Errorf("invalid session id")
	}
	// Parent-first recursive purge: mark parent and all descendants stopping
	// and drop parent/descendant outbox notices BEFORE deleting parent so no
	// child can deliver a late completion notice or resurrect the parent.
	var descendants []subagentKillMeta
	if a.subagents != nil {
		descendants = a.subagents.BeginParentPurge(id)
	}
	var swarmTargets []swarmKillTarget
	if a.swarms != nil {
		swarmTargets = a.swarms.BeginParentPurge(id)
	}
	// Best-effort: cancel running jobs of this session via bg supervisor.
	if a.bg != nil {
		reply := make(chan any, 1)
		a.sendBounded(Envelope{Payload: bgJobsOfMsg{SessionID: id, Reply: reply}}, replyTimeout)
		select {
		case r := <-reply:
			if ids, ok := r.([]string); ok {
				for _, jid := range ids {
					creply := make(chan any, 1)
					a.sendBounded(Envelope{Payload: bgCancelMsg{JobID: jid, Reply: creply}}, replyTimeout)
					select {
					case <-creply:
					case <-time.After(replyTimeout):
					}
				}
			}
		case <-time.After(replyTimeout):
		}
		// V2-003: the deleted session's pending notices die with it —
		// a late delivery must never resurrect the session. This send is
		// retried until the supervisor loop accepts it (or the bound
		// expires and the drop is traced). Belt-and-braces (audit bug 71):
		// if the drop message could not be queued, remove the notice/pid
		// files directly (supervisor.purge does the same via
		// PurgeSessionBookkeeping — a lost message must not leak them).
		if !a.sendBounded(Envelope{Payload: bgDropNoticesMsg{SessionID: id}}, 5*time.Second) {
			a.bg.PurgeSessionBookkeeping(id)
		}
	}
	if a.purge == nil {
		if a.swarms != nil {
			a.swarms.AbortParentPurge(id)
		}
		err := fmt.Errorf("session purge unavailable")
		if a.emit != nil {
			a.emit(map[string]any{"type": "error", "hostId": a.host(), "sessionId": id, "message": err.Error()})
		}
		return err
	}
	if err := a.purge(id); err != nil {
		if a.swarms != nil {
			a.swarms.AbortParentPurge(id)
		}
		a.emit(map[string]any{"type": "error", "hostId": a.host(), "sessionId": id, "message": err.Error()})
		return err
	}
	a.emit(map[string]any{"type": "session_deleted", "hostId": a.host(), "sessionId": id})
	if a.onEvent != nil {
		a.onEvent("sessions")
	}
	// Parent is now deleted and tombstoned: cascade stop + bg reap + child
	// purge + isolated worktree/clone cleanup across all descendants.
	if a.subagents != nil {
		a.subagents.CascadePurgeDescendants(id, descendants, a.purge)
	}
	if a.swarms != nil {
		a.swarms.CascadePurgeSwarm(id, swarmTargets, a.purge)
	}
	return nil
}

// stampHarnessSessionPayload adds explicit "kind" / "sessionKind" markers to
// session_data / session_created payloads for harness_assistant sessions so
// clients immediately recognize them without modifying turn_live.go.
func stampHarnessSessionPayload(payload map[string]any, rec *SessionRecord) map[string]any {
	if payload == nil || !isHarnessAssistantRecord(rec) {
		return payload
	}
	payload["kind"] = SessionKindHarnessAssist
	payload["sessionKind"] = SessionKindHarnessAssist
	return payload
}

func (a *sessionAdmin) createSession(cwd, title, model string, options SessionOptions, requestID string) bool {
	return a.createSessionWithKind(cwd, title, model, options, "", requestID)
}

func (a *sessionAdmin) createSessionWithKind(cwd, title, model string, options SessionOptions, sessionKind string, requestID string) bool {
	isHarness := isHarnessAssistantSession(strings.TrimSpace(sessionKind))
	if strings.TrimSpace(options.Access) == "" {
		if cfg := a.cfg.load(); cfg != nil {
			switch strings.ToLower(strings.TrimSpace(cfg.Settings.DefaultAccess)) {
			case "auto", "ask", "full":
				options.Access = strings.ToLower(strings.TrimSpace(cfg.Settings.DefaultAccess))
			default:
				if cfg.Settings.JailByDefault {
					options.Access = "auto"
				} else {
					options.Access = "full"
				}
			}
		} else {
			options.Access = "auto"
		}
	}
	if isHarness {
		options.Mode = "agentic"
	} else if strings.TrimSpace(options.Mode) == "" {
		inferredMode := ""
		for _, choice := range options.Skills {
			name := strings.TrimSpace(choice.Name)
			if name == "" {
				continue
			}
			sk, ok := skillRegistry().get(name)
			if !ok || !sk.Base {
				continue
			}
			if usable, err := skills.UsableValue(sk, ""); err != nil || usable == "never" {
				continue
			}
			if m := strings.TrimSpace(sk.Mode); m != "" {
				inferredMode = m
				break
			}
		}
		if inferredMode != "" {
			options.Mode = inferredMode
		} else if trimmedCwd := strings.TrimSpace(cwd); trimmedCwd != "" && trimmedCwd != "~" {
			home, homeErr := os.UserHomeDir()
			expanded := trimmedCwd
			if strings.HasPrefix(expanded, "~/") && homeErr == nil && home != "" {
				expanded = filepath.Join(home, expanded[2:])
			}
			absCwd, cwdErr := filepath.Abs(expanded)
			absHome, absHomeErr := filepath.Abs(home)
			if cwdErr == nil && (homeErr != nil || absHomeErr != nil || !pathSamePlatform(absCwd, absHome)) {
				options.Mode = "agentic"
			}
		}
	}
	norm := normalizedOptions(options)
	if isHarness {
		norm.Mode = "agentic"
	}

	cwd = strings.TrimSpace(cwd)
	if isHarness || norm.Mode == "talk" {
		home, _ := os.UserHomeDir()
		cwd = home
	} else if cwd == "" || cwd == "~" {
		home, _ := os.UserHomeDir()
		cwd = home
	} else if strings.HasPrefix(cwd, "~/") {
		home, _ := os.UserHomeDir()
		cwd = filepath.Join(home, cwd[2:])
	}
	var err error
	cwd, err = filepath.Abs(cwd)
	if err == nil {
		err = os.MkdirAll(cwd, 0o755)
	}
	var info os.FileInfo
	var statErr error
	if err == nil {
		info, statErr = os.Stat(cwd)
	}
	if err != nil || statErr != nil || !info.IsDir() {
		a.emit(map[string]any{"type": "error", "hostId": a.host(), "requestId": requestID, "message": "Select an existing project folder before starting a conversation"})
		return false
	}
	sessID := "sess_" + randomID8() + randomID8()
	title = strings.TrimSpace(title)
	titleSource := "manual"
	if title == "" {
		title = "New conversation"
		titleSource = "pending"
	}
	var lastModel string
	if cfg := a.cfg.load(); cfg != nil && cfg.LastSelection != nil {
		lastModel = cfg.LastSelection.Model
	}
	if model == "" {
		model = lastModel
	}
	now := time.Now().UnixMilli()
	// Enforce at most ONE active base: true skill matching norm.Mode (pinned
	// at priority 1), followed by enabled add-ons in client order.
	recSkills := map[string]skills.SessionSkill{}
	if isHarness {
		addonSkills := map[string]skills.SessionSkill{}
		seenChoice := map[string]bool{}
		addonPrio := 1
		for _, choice := range options.Skills {
			name := strings.TrimSpace(choice.Name)
			if name == "" || name == "harness_assistant" || seenChoice[name] {
				continue
			}
			sk, ok := skillRegistry().get(name)
			if !ok || sk.Base {
				continue
			}
			if usable, err := skills.UsableValue(sk, ""); err != nil || usable == "never" {
				continue
			}
			seenChoice[name] = true
			addonSkills[name] = skills.SessionSkill{Priority: addonPrio, Active: true, Usable: choice.Usable}
			addonPrio++
		}
		normAddons := skillRegistry().normalizeSessionSkills(addonSkills)
		recSkills["harness_assistant"] = skills.SessionSkill{Priority: 1, Active: true, Usable: "never"}
		addonNames := make([]string, 0, len(normAddons))
		for name := range normAddons {
			if name != "harness_assistant" {
				addonNames = append(addonNames, name)
			}
		}
		sortSkillsByNamePriority(normAddons, addonNames)
		prio := 2
		for _, name := range addonNames {
			st := normAddons[name]
			st.Priority = prio
			recSkills[name] = st
			prio++
		}
	} else {
		var baseChoice *SkillChoice
		var addons []SkillChoice
		seenChoice := map[string]bool{}
		for _, choice := range options.Skills {
			name := strings.TrimSpace(choice.Name)
			if name == "" || name == "harness_assistant" || seenChoice[name] {
				continue
			}
			sk, ok := skillRegistry().get(name)
			if !ok {
				continue
			}
			if usable, err := skills.UsableValue(sk, ""); err != nil || usable == "never" {
				continue // never: base-only, invisible even to the user
			}
			seenChoice[name] = true
			if sk.Base {
				if baseChoice != nil || !skillModeMatches(sk, norm.Mode) {
					continue
				}
				c := choice
				c.Name = name
				baseChoice = &c
				continue
			}
			c := choice
			c.Name = name
			addons = append(addons, c)
		}
		prio := 1
		if baseChoice != nil {
			recSkills[baseChoice.Name] = skills.SessionSkill{Priority: prio, Active: true, Usable: baseChoice.Usable}
			prio++
		}
		for _, c := range addons {
			recSkills[c.Name] = skills.SessionSkill{Priority: prio, Active: true, Usable: c.Usable}
			prio++
		}
		recSkills = skillRegistry().normalizeSessionSkills(recSkills)
	}
	rec := &SessionRecord{
		Options: norm, ID: sessID, CWD: cwd,
		Title: title, TitleSource: titleSource, Model: model,
		Status: "idle", Jailed: norm.Access == "ask" || norm.Access == "auto",
		CreatedAt: now, UpdatedAt: now,
		Skills: recSkills,
	}
	if isHarness {
		rec.SessionKind = SessionKindHarnessAssist
	}
	st := newDiskStore(a.dataDir)
	if err := st.writeMetaV2(rec.ID, recordMeta(rec)); err != nil {
		a.emit(map[string]any{"type": "error", "hostId": a.host(), "requestId": requestID, "message": "Failed to create session: " + err.Error()})
		return false
	}
	if eng := a.search; eng != nil {
		_ = eng.UpdateSessionMeta(rec.ID, rec.Title, rec.CWD, rec.UpdatedAt)
	} else if eng := getSearchEngine(a.dataDir); eng != nil {
		_ = eng.UpdateSessionMeta(rec.ID, rec.Title, rec.CWD, rec.UpdatedAt)
	}
	payload := stampHarnessSessionPayload(sessionPayloadPaged(rec, 0), rec)
	a.emit(map[string]any{"type": "session_created", "requestId": requestID, "hostId": a.host(), "session": payload})
	if a.onEvent != nil {
		a.onEvent("sessions")
	}
	return true
}
