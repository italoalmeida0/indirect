package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/filetrack"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/rules"
	"indirect/indirect-code-daemon/packages/runner"
	"indirect/indirect-code-daemon/packages/skills"
)

// turnWorker runs one agent turn on a daughter goroutine of the session
// actor. It NEVER touches actor state directly: every mutation is a message
// sent to act.inbox, processed in order by the actor loop. Reads of actor
// state happen through snapshots taken at worker start (model, options,
// messages) — mid-turn changes (configureSession) are picked up via
// BeforeRequest round-trips through the actor.
//
// Lifecycle: startTurnWorker returns immediately; completion (success,
// cancel, error) is reported as workerFinishedMsg. A stale worker (gen
// mismatch) is ignored by the actor.

// workerSnapshot is the actor state a turn needs, copied at start.
type workerSnapshot struct {
	gen           int
	epoch         int
	jailed        bool
	promptMeta    map[string]string
	lastDate      string
	lastMode      string
	lastModel     string
	turnIndex     int
	hotBaseTurn   int
	hotBaseMsgIdx int
	totalTurns    int
	totalMsgs     int
	model         string
	options       SessionOptions
	messages      []provider.Message
	usage       provider.Usage
	compaction  *core.CompactionState
	context     *SessionContext
	attachments []AttachmentRef
	cwd         string
	prompt      string
	attachIDs   []string
	incoming    []filetrack.TrackedFile
	// todos and bgTasks snapshot the session's live plan and running
	// background tasks at turn start: the opening system reminder
	// reports them, and the worker tracks todo updates from there.
	todos   []tools.TodoItem
	bgTasks []BgTask
	// widgets snapshot the session's widget store (generative-ui) at
	// turn start; live reads/writes round-trip through the actor.
	widgets []tools.WidgetFile
	// skills snapshot the session's skill selection at turn start. They
	// drive the effective tool policy and the ephemeral <skill> prefix
	// (request-only, never persisted).
	skills map[string]skills.SessionSkill
	// sessionGrants snapshot the session's scoped permission grants.
	sessionGrants []tools.PermissionRule
	// resume, when True, continues the fused transcript via agent.Continue
	// instead of opening a new user turn (crash/watchdog resume path).
	compact   bool
	resume    bool
	resumeGen int
	// seeded: the actor already inserted the user row (atomic
	// discard&resend/fork&resend). The worker runs Continue — no duplicate
	// user row, and the row survives even if this turn never starts.
	seeded bool
	// Multi-agent / subagent / swarm / app_builder metadata copied from SessionRecord at turn start.
	sessionKind     string
	appID           string
	parentSessionID string
	rootSessionID   string
	swarmID         string
	agentName       string
	agentRole       string
	agentProfile    string
	addedBy         string
	swarmLeaseEpoch int64
	depth             int
	forceReadOnly     bool
	skillEpoch        SkillEpochState
	seenNestedAgents  []string
	seenPathRules     []string
	knownReadFiles    []string
	knownWrittenFiles []string
	readLedger        []tools.ReadLedgerEntry
	cacheBaseline     core.CacheBaseline
	// Goal Mode turn snapshot fields (root agent only).
	goalActive       bool
	goalWrapUp       bool
	goalInitReminder string
}

func cloneReadLedgerEntries(in []tools.ReadLedgerEntry) []tools.ReadLedgerEntry {
	if len(in) == 0 {
		return nil
	}
	out := make([]tools.ReadLedgerEntry, len(in))
	for i, e := range in {
		out[i] = tools.ReadLedgerEntry{
			Path:   e.Path,
			SHA256: e.SHA256,
			Ranges: append([]tools.LineRange(nil), e.Ranges...),
		}
	}
	return out
}

// workerEnv are the actor services the worker may call. All are
// goroutine-safe by construction (mailbox or atomic).
type workerEnv struct {
	cfg       *configCell
	store     *diskStore
	emit      func(any)
	inbox     chan Envelope   // actor inbox (for state-change messages)
	done      <-chan struct{} // actor lifetime, independent of work cancellation
	actorID   string
	bg        *bgSupervisor
	subagents *subagentSupervisor
	swarms    *swarmSupervisor
	plugins   *pluginsActor
	mcpSup    *mcpSupervisor
	appsSup   *appsSupervisor
	pdfIngest *pdfIngestService
	secrets   *secretsStore
	rootDir   string
	hostID    func() string
	brainDir  func(sessionID string) string
}

// snapshotTurn copies everything the worker needs. Call on-loop only:
// off-loop callers race with the actor's next mutation (report item: the
// -race caught startTurnWithMeta's `go` closure touching `a`).
func snapshotTurn(act *sessionActor, gen int, prompt string, meta map[string]string) (workerSnapshot, workerEnv) {
	snap := workerSnapshot{
		gen: gen, epoch: act.epoch, turnIndex: act.rec.TurnSeq, jailed: act.jailed,
		hotBaseTurn:   act.rec.HotBaseTurn,
		hotBaseMsgIdx: act.rec.HotBaseMsgIdx,
		totalTurns:    max(act.rec.TotalTurns, act.rec.TurnSeq),
		totalMsgs:     act.rec.globalMsgCount(),
		model:         act.rec.Model, options: normalizedOptionsWithJail(act.recordOptions(), act.rec.Jailed || act.jailed),
		messages: cloneMessages(act.rec.Messages),
		usage:       act.rec.Usage,
		compaction:  cloneJSON(act.rec.Compaction),
		context:     cloneJSON(act.rec.Context),
		attachments: append([]AttachmentRef(nil), act.rec.Attachments...),
		todos:       append([]tools.TodoItem(nil), act.rec.Todos...),
		widgets:       append([]tools.WidgetFile(nil), act.rec.Widgets...),
		skills:        cloneSkillsMap(act.rec.Skills),
		sessionGrants: append([]tools.PermissionRule(nil), act.rec.SessionGrants...),
		bgTasks:       runningBgTasks(act.rec.BgTasks),
		cwd:         act.rec.CWD,
		prompt:      prompt,
		promptMeta:  cloneJSON(meta),
		compact:         meta["operation"] == "compact",
		lastDate:        act.rec.LastDate, lastMode: act.rec.LastMode, lastModel: act.rec.LastModel,
		sessionKind:     act.rec.SessionKind,
		appID:           act.rec.AppID,
		parentSessionID: act.rec.ParentSessionID,
		rootSessionID:   act.rec.RootSessionID,
		swarmID:         act.rec.SwarmID,
		agentName:       act.rec.AgentName,
		agentRole:       act.rec.AgentRole,
		agentProfile:    act.rec.AgentProfile,
		addedBy:         act.rec.AddedBy,
		swarmLeaseEpoch: parseSwarmLeaseEpoch(meta),
		depth:             act.rec.Depth,
		forceReadOnly:     isReadOnlySubagent(act.rec),
		skillEpoch:        act.skillEpoch.Clone(),
		seenNestedAgents:  append([]string(nil), act.seenNestedAgents...),
		seenPathRules:     append([]string(nil), act.seenPathRules...),
		knownReadFiles:    append([]string(nil), act.knownReadFiles...),
		knownWrittenFiles: append([]string(nil), act.knownWrittenFiles...),
		readLedger:        cloneReadLedgerEntries(act.readLedger),
		cacheBaseline:     act.cacheBaseline,
		goalActive:        act.hasActiveGoal(),
		goalWrapUp:        act.isGoalWrapUp(),
	}
	rootDir := ""
	if act.store != nil {
		rootDir = act.store.rootDir()
	}
	inbox, done, epoch := act.inbox, act.done, act.epoch
	emitFn := act.emit
	if inbox != nil {
		// Actor-backed workers must never invoke act.emit off-actor:
		// a.emit mutates actor-owned transcript state. Funnel through inbox
		// as workerEmitMsg so gen/orphan fencing and transcript sequencing
		// happen strictly on the actor goroutine.
		emitFn = func(ev any) {
			select {
			case inbox <- Envelope{Payload: workerEmitMsg{gen: gen, event: ev}, Epoch: epoch}:
			case <-done:
			}
		}
	}
	cfgRef, store := act.cfgRef(), act.store
	env := workerEnv{
		cfg: cfgRef, store: store, emit: emitFn, inbox: inbox,
		actorID: act.id, bg: act.bg, subagents: act.subagents, swarms: act.swarms, plugins: act.plugins, mcpSup: act.mcpSup, appsSup: act.appsSup, pdfIngest: act.pdfIngest, secrets: act.secrets,
		rootDir:  rootDir,
		done:     done,
		hostID:   func() string { return cfgRef.load().HostID },
		brainDir: func(sid string) string { return store.ensureBrainDir(sid) },
	}
	return snap, env
}

// recordOptions reads options without locking: called on the actor
// goroutine only.
func (a *sessionActor) recordOptions() SessionOptions { return a.rec.Options }

// cfgRef exposes the supervisor config cell to the worker.
func (a *sessionActor) cfgRef() *configCell { return a.supCfg }

func determineFinishMode(snap workerSnapshot) string {
	finishMode := normalizedOptions(snap.options).Mode
	type modeSkill struct {
		name     string
		priority int
	}
	var activeModes []modeSkill
	for name, s := range snap.skills {
		if s.Active && (name == "plan" || name == "learning" || name == "build" || name == "swarm") {
			activeModes = append(activeModes, modeSkill{name: name, priority: s.Priority})
		}
	}
	sort.Slice(activeModes, func(i, j int) bool {
		if activeModes[i].priority != activeModes[j].priority {
			return activeModes[i].priority < activeModes[j].priority
		}
		return activeModes[i].name < activeModes[j].name
	})
	if len(activeModes) > 0 && (activeModes[0].name == "plan" || activeModes[0].name == "learning" || activeModes[0].name == "swarm") {
		return activeModes[0].name
	}
	return finishMode
}

// runTurnWorker executes the agent loop. Terminal: exactly one
// workerFinishedMsg to env.inbox.
func runTurnWorker(ctx context.Context, env workerEnv, snap workerSnapshot) {
	var w *turnBridge
	finished := func(cancelled bool, errStr, errKind string) {
		msg := workerFinishedMsg{gen: snap.gen, cancelled: cancelled, err: errStr, errKind: errKind}
		if w != nil {
			w.skillMu.Lock()
			ep := w.skillEpoch.Clone()
			w.skillMu.Unlock()
			msg.skillEpoch = &ep
			if w.nestedAgents != nil {
				msg.seenNestedAgents = w.nestedAgents.SeenKeys()
			}
			if w.pathRuleMatcher != nil {
				msg.seenPathRules = w.pathRuleMatcher.SeenKeys()
			}
			if w.fileTracker != nil {
				msg.knownReadFiles, msg.knownWrittenFiles = w.fileTracker.Snapshot()
				msg.hasReadLedger = true
				msg.readLedger = w.fileTracker.SnapshotReadLedger()
			}
			if w.agent != nil {
				msg.hasCacheBaseline = true
				msg.cacheBaseline = w.agent.CacheBaseline()
			}
			w.fatalMu.Lock()
			if w.goalCrashLockout != nil {
				cp := *w.goalCrashLockout
				cp.jobIDs = append([]string(nil), cp.jobIDs...)
				cp.partialLogs = append([]string(nil), cp.partialLogs...)
				msg.goalCrashLockout = &cp
			}
			w.fatalMu.Unlock()
		}
		select {
		case env.inbox <- Envelope{Payload: msg, Epoch: snap.epoch}:
		case <-env.done:
		}
	}
	cfg := env.cfg.load()
	if cfg == nil {
		finished(false, "no config", "error")
		return
	}
	w = &turnBridge{env: env, snap: snap, cfg: *cfg, ctx: ctx, lastFoldSig: foldSigOf(snap.compaction), lastPersistedModel: snap.lastModel}
	defer w.clearPinnedSecrets()
	if err := w.run(); err != nil {
		if ctx.Err() != nil || w.vaultCancelled.Load() {
			finished(true, "", "")
			return
		}
		if errors.Is(err, errGoalResumeScopeLockout) {
			finished(true, "", "")
			return
		}
		kind := "error"
		if core.ClassifyQuotaOrCapacityError(err) != nil || isSwarmQuotaErrorString(err.Error()) {
			kind = "quota"
		}
		finished(false, err.Error(), kind)
		return
	}
	finished(ctx.Err() != nil || w.vaultCancelled.Load(), "", "")
}

// turnBridge holds per-turn execution state: agent, hooks, tracker.
type turnBridge struct {
	env  workerEnv
	snap workerSnapshot
	cfg  DaemonConfig
	ctx  context.Context

	sessionCWD         string
	modelToUse         string
	lastPersistedModel string
	// todos tracks the session's checklist on the worker goroutine:
	// seeded from the snapshot, replaced by every todo tool call.
	// Live-state reminders and the finish gate read it.
	todos []tools.TodoItem
	// widgets tracks the session's widget store on the worker goroutine
	// (seeded from the snapshot); live reads/writes round-trip through
	// the actor via widgetStoreBridge.
	widgets []tools.WidgetFile
	// skillEff is the resolved skill policy for this turn (base mode,
	// approval mode, tool permissions, ordered skill bodies). skillUses
	// records use_skill calls to fold/activate at turn end.
	skillMu         sync.Mutex
	skillEff        skills.Effective
	skillEpoch      SkillEpochState
	skillUses       []skillUseRecord
	skillPolicyInit bool
	lastSkillFP     string
	lastSkillMode   string
	lastSkillOrder  []string
	// skillsSent names the skills whose body a use_skill result of THIS
	// worker already returned (the actor's InContext echo only arrives at
	// the next refresh, so two calls in one response would otherwise both
	// carry the body). lastSkillDelivered hands LoadSkill's outcome to the
	// RecordSkillUse call that immediately follows it.
	skillsSent         map[string]bool
	lastSkillDelivered bool
	// mutationSeq counts edit/write calls this turn; jobMutationMark
	// records it per background job at registration. The exact-
	// duplicate bg guard refuses only while no file mutation landed
	// after the running job started (its result cannot be stale).
	mutationSeq      int
	jobMutationMark  map[string]int
	toolNames        map[string]string
	toolArgs         map[string]json.RawMessage
	eagerBindingsPtr atomic.Pointer[map[string]mcpToolBinding]
	grantsMu         sync.RWMutex
	sessionGrants    []tools.PermissionRule
	activeToolMu     sync.Mutex
	activeCallID     string
	activeTool       string
	activeArgs       json.RawMessage
	activeCallGrants map[string][]tools.PermissionRule
	midExecSeq       uint64
	sandbox          *tools.Sandbox
	brainDir         string
	swarmScratchDir  string
	mcpCacheDir      string
	pdfCacheDir      string
	mcpPromptSection  string
	fileTracker       *tools.FileTracker
	nestedAgents      *tools.NestedAgentsTracker
	pathRuleMatcher   *rules.PathRuleMatcher
	execScriptTool    *tools.ExecScriptTool
	exploreTool       *tools.ExploreTool
	inspectImagesTool *tools.InspectImagesTool
	agent           *core.Agent
	client          provider.Client
	modelMu         sync.RWMutex
	modelInfo       provider.Model
	lastModelFetch  time.Time
	nowFunc         func() time.Time
	fatalMu          sync.Mutex
	fatalErr         error
	pinnedSecretsMu  sync.RWMutex
	pinnedSecrets    []SecretEntry
	goalCrashLockout *goalCrashLockoutInfo
	turnCancel       context.CancelFunc
	vaultCancelled   atomic.Bool
	eventMu         sync.Mutex
	reg             core.Registry
	tfc             *turnFileChanges
	live            *liveTracker
	currentStep      int
	lastFoldSig      foldCompactionSig
	lastWaitExtendMs atomic.Int64
	usageMu          sync.Mutex
	lastEvUsage      provider.Usage
	hasEvUsage       bool
}

type foldCompactionSig struct {
	count         int
	keepFrom      int
	prunedBefore  int
	nBlocks       int
	learnedWindow int
}

func foldSigOf(state *core.CompactionState) foldCompactionSig {
	if state == nil {
		return foldCompactionSig{}
	}
	return foldCompactionSig{
		count:         state.Count,
		keepFrom:      state.KeepFrom,
		prunedBefore:  state.PrunedBefore,
		nBlocks:       len(state.Blocks),
		learnedWindow: state.LearnedContextWindow,
	}
}

func (w *turnBridge) run() error {
	cfg := w.cfg
	w.sessionCWD = w.snap.cwd
	if w.sessionCWD != "" && inspectWorkspace(w.sessionCWD).Status != "available" {
		rv := w.recordView()
		w.emit(map[string]any{"type": "session_data", "hostId": cfg.HostID, "session": stampHarnessSessionPayload(sessionPayloadPaged(rv, 0), rv)})
		return fmt.Errorf("workspace unavailable")
	}
	apiBase := gatewayAPIBase(cfg.GatewayURL)
	initialModel := gatewayModel(w.ctx, cfg.GatewayURL, cfg.DaemonToken, w.snap.model)
	w.noteModelFetch()
	if effort := canonicalReasoning(w.snap.options.Effort); effort != "" && effort != "none" {
		initialModel.Reasoning = true
	}
	w.modelMu.Lock()
	w.modelInfo = initialModel
	w.modelToUse = initialModel.ID
	w.modelMu.Unlock()
	w.client = w.wrapClient(provider.NewGatewayAnthropic(cfg.APIKey, apiBase, initialModel))

	sb := tools.NewSandbox(w.sessionCWD)
	w.sandbox = sb
	w.grantsMu.Lock()
	w.sessionGrants = append([]tools.PermissionRule(nil), w.snap.sessionGrants...)
	w.grantsMu.Unlock()
	brainDir := w.env.brainDir(w.env.actorID)
	w.brainDir = brainDir
	if brainDir != "" {
		_ = os.MkdirAll(brainDir, 0o700)
		sb.AllowExtra(brainDir)
	}
	// Grant strictly READ-ONLY jail access to <root>/mcp/ for lazy MCP tool
	// schema files and <root>/pdf_cache/ for ingested PDF Markdown/visuals —
	// NEVER AllowExtra (which grants read-write).
	if w.env.rootDir != "" {
		mcpDir := filepath.Join(w.env.rootDir, "mcp")
		w.mcpCacheDir = mcpDir
		sb.AllowReadOnlyExtra(mcpDir)

		pdfCacheDir := filepath.Join(w.env.rootDir, "pdf_cache")
		_ = os.MkdirAll(pdfCacheDir, 0o700)
		w.pdfCacheDir = pdfCacheDir
		sb.AllowReadOnlyExtra(pdfCacheDir)
	} else if w.env.pdfIngest != nil && w.env.pdfIngest.CacheRoot() != "" {
		pdfCacheDir := w.env.pdfIngest.CacheRoot()
		_ = os.MkdirAll(pdfCacheDir, 0o700)
		w.pdfCacheDir = pdfCacheDir
		sb.AllowReadOnlyExtra(pdfCacheDir)
	}
	// Refresh workspace .indirect/ customizations and wake any lazy-connect
	// trusted workspace MCP servers before resolving tools and system prompt.
	if w.env.plugins != nil && w.sessionCWD != "" {
		w.env.plugins.RefreshWorkspace(w.sessionCWD)
	}
	if w.env.mcpSup != nil && w.sessionCWD != "" {
		w.env.mcpSup.EnsureWorkspaceConnected(w.sessionCWD, 5*time.Second)
	}
	if effectiveSessionJailed(w.snap.options.Access, w.snap.jailed) {
		sb.Lock()
	}
	sb.SetMidExecApprover(w.midExecApprove, w.onMidExecApprovalWait)
	// Skill policy for this turn: base mode ceiling + active skills by
	// priority (approval mode, tool permissions, ordered bodies). The
	// <skill> prefix is built from this and injected request-side only.
	if err := w.resolveSkillPolicy(); err != nil {
		return err
	}
	swarmScratchDir := w.syncSwarmScratchDir()
	w.tfc = beginTurnTracking(w.sessionCWD, w.snap.turnIndex, brainDir, swarmScratchDir)
	w.tfc.redact = w.redactSecretString
	if len(w.snap.incoming) > 0 {
		w.tfc.tracker = filetrack.RestoreTurnTracker(dropBrainTracked(w.snap.incoming, brainDir, swarmScratchDir))
	}
	w.live = &liveTracker{}
	w.todos = append([]tools.TodoItem(nil), w.snap.todos...)
	w.widgets = append([]tools.WidgetFile(nil), w.snap.widgets...)
	w.applySandboxSkillPolicy()

	// Every command runs through the crash-only runner (decided D6).
	// Tests and headless workers without a store keep the direct path.
	var runnerStart tools.Starter
	if w.env.store != nil {
		runnerStart = runnerStarterWithRedactor(w.env.store.rootDir(), w.env.actorID, brainDir, w.redactSecretString)
	}

	fetchBrainDir := ""
	if canonicalSessionMode(w.snap.options.Mode) == "agentic" {
		fetchBrainDir = brainDir
	}
	var pdfIngestFn tools.PDFIngestFunc
	var pdfRenderFn tools.PDFRenderPageFunc
	if w.env.pdfIngest != nil {
		pdfIngestFn = w.ingestPDF
		pdfRenderFn = w.env.pdfIngest.RenderPage
	}
	w.skillEpoch = w.snap.skillEpoch.Clone()
	ft := tools.NewFileTracker()
	seedFileTrackerFromSession(ft, w.sessionCWD, w.snap)
	w.fileTracker = ft
	nestedAgents := w.newNestedAgentsTracker()
	w.nestedAgents = nestedAgents
	w.pathRuleMatcher = rules.NewPathRuleMatcher(nil)
	w.pathRuleMatcher.MarkSeenKeys(w.snap.seenPathRules)

	readTool := &tools.ReadTool{
		CWD:              w.sessionCWD,
		Sandbox:          sb,
		Changes:          w.tfc.tracker,
		BrainDir:         brainDir,
		FileTracker:      ft,
		NestedAgents:     nestedAgents,
		PathRulesContext: w.matchPathRulesForAbsPath,
		PDFIngest:        pdfIngestFn,
		PDFRenderPage:    pdfRenderFn,
		Convert:          w.requestConvert,
	}
	writeTool := &tools.WriteTool{
		CWD:                   w.sessionCWD,
		Sandbox:               sb,
		Changes:               w.tfc.tracker,
		BrainDir:              brainDir,
		FileTracker:           ft,
		CompactedFileAdvisory: w.compactedFileAdvisory,
	}
	editTool := &tools.EditTool{
		CWD:                   w.sessionCWD,
		Sandbox:               sb,
		Changes:               w.tfc.tracker,
		BrainDir:              brainDir,
		FileTracker:           ft,
		CompactedFileAdvisory: w.compactedFileAdvisory,
		PathRulesContext:      w.matchPathRulesForAbsPath,
	}
	globTool := &tools.GlobTool{CWD: w.sessionCWD, Sandbox: sb}
	searchTool := &tools.SearchTool{CWD: w.sessionCWD, Sandbox: sb}
	inspectTool := &tools.InspectTool{CWD: w.sessionCWD, Sandbox: sb}
	sessionHistoryTool := &tools.SessionHistoryTool{Source: w.sessionHistorySnapshot}
	execScriptTool := &tools.ExecScriptTool{
		CWD:          w.sessionCWD,
		Sandbox:      sb,
		Slow:         w.slowHook(),
		LogDir:       brainDir,
		BrainDir:     brainDir,
		Starter:      runnerStart,
		FileTracker:  ft,
		ReadOnlyMode: w.isExecScriptReadOnly(),
		PTC: &tools.PTCOptions{
			Read:            readTool,
			Search:          searchTool,
			Glob:            globTool,
			Inspect:         inspectTool,
			SessionHistory:  sessionHistoryTool,
			CheckReadPolicy: w.checkPTCReadPolicy,
			OnToolCalled:    w.onPTCToolCalled,
			BrainDir:        brainDir,
		},
	}
	w.execScriptTool = execScriptTool
	baseTools := []core.Tool{
		readTool,
		writeTool,
		editTool,
		&tools.BashTool{CWD: w.sessionCWD, Sandbox: sb, Slow: w.slowHook(), LogDir: brainDir, BrainDir: brainDir, Starter: runnerStart},
		globTool,
		searchTool,
		inspectTool,
		&tools.WebSearchTool{CWD: w.sessionCWD, Sandbox: sb},
		&tools.FetchURLTool{CWD: w.sessionCWD, Sandbox: sb, BrainDir: fetchBrainDir},
		execScriptTool,
	}
	bgCancelTool := &tools.BgCancelTool{Host: w, SessionID: w.env.actorID}
	bgCheckTool := &tools.BgCheckTool{Host: w, SessionID: w.env.actorID}
	bgAwaitTool := &tools.BgAwaitTool{Host: w, SessionID: w.env.actorID}
	questionTool := &tools.QuestionTool{Ask: w.askQuestions}
	todoTool := &tools.TodoTool{Update: w.updateTodos}
	widgetStore := &widgetStoreBridge{w: w}
	widgetLint := tools.WidgetLintFunc(w.widgetLint)
	widgetSetTool := &tools.WidgetSetTool{Store: widgetStore, Lint: widgetLint, AllowSrcFile: normalizedOptions(w.snap.options).Mode != "talk", Sandbox: sb, CWD: w.sessionCWD}
	widgetListTool := &tools.WidgetListTool{Store: widgetStore}
	widgetLintTool := &tools.WidgetLintTool{Store: widgetStore, Lint: widgetLint}
	widgetReadTool := &tools.WidgetReadTool{Store: widgetStore}
	widgetEditTool := &tools.WidgetEditTool{Store: widgetStore, Lint: widgetLint}
	finishTool := &tools.FinishEntireRequestTool{Mode: determineFinishMode(w.snap), OnFinish: func() error { return nil }, IncompleteCheck: w.finishBlockWarning}
	checkpointTool := &tools.CheckpointTool{}
	messageUserTool := &tools.MessageUserTool{
		Recipient: messageUserRecipient(w.snap.sessionKind),
		OnSend:    w.onMessageUser,
	}
	useSkillTool := &tools.UseSkillTool{Host: w}
	rootCacheKey := effectiveRootSessionID(w.snap, w.env.actorID)
	exploreTool := &tools.ExploreTool{
		Client:               w.newSubagentClient(w.modelInfo),
		Model:                w.modelToUse,
		CWD:                  w.sessionCWD,
		Sandbox:              sb,
		BrainDir:             brainDir,
		Reasoning:            w.snap.options.Effort,
		MaxTokens:            maxOutputTokens(w.modelInfo),
		ContextWindow:        w.modelInfo.ContextWindow,
		AutoCompactThreshold: w.cfg.Settings.AutoCompactThreshold,
		SessionID:            rootCacheKey,
		SessionHistory:       sessionHistoryTool,
		PDFIngest:            pdfIngestFn,
		PDFRenderPage:        pdfRenderFn,
		OnUsage:              w.onSubagentUsage,
		BeforeSubTool:        w.checkExploreSubTool,
		RedactText:           w.redactSecretString,
		RedactToolResult:     w.redactToolResult,
	}
	w.exploreTool = exploreTool
	inspectImagesTool := &tools.InspectImagesTool{
		Client:          w.newSubagentClient(w.modelInfo),
		Model:           w.modelToUse,
		ModelInfo:       w.modelInfo,
		MaxTokens:       maxOutputTokens(w.modelInfo),
		CWD:             w.sessionCWD,
		Sandbox:         sb,
		BrainDir:        brainDir,
		SessionID:       rootCacheKey,
		PDFRenderPage:   pdfRenderFn,
		ResolveProvider: w.resolveInspectImagesProvider,
		OnUsage:         w.onSubagentUsage,
	}
	w.inspectImagesTool = inspectImagesTool
	invokeSubagentTool := &tools.InvokeSubagentTool{Host: w.env.subagents, SessionID: w.env.actorID}
	sendMessageTool := &tools.SendMessageTool{Host: w.env.subagents, SessionID: w.env.actorID}
	awaitSubagentsTool := &tools.AwaitSubagentsTool{Host: w.env.subagents, SessionID: w.env.actorID}
	manageSubagentsTool := &tools.ManageSubagentsTool{Host: w.env.subagents, SessionID: w.env.actorID}
	swarmTool := &tools.SwarmTool{Host: w.env.swarms, SessionID: w.env.actorID, LeaseEpoch: w.snap.swarmLeaseEpoch}
	postMessageTool := &tools.PostMessageTool{Host: w.env.swarms, SessionID: w.env.actorID, LeaseEpoch: w.snap.swarmLeaseEpoch}
	readBoardTool := &tools.ReadBoardTool{Host: w.env.swarms, SessionID: w.env.actorID}
	swarmWaitTool := &tools.SwarmWaitTool{Host: w.env.swarms, SessionID: w.env.actorID, LeaseEpoch: w.snap.swarmLeaseEpoch}
	swarmPlanTool := &tools.SwarmPlanTool{Host: w.env.swarms, SessionID: w.env.actorID}
	allTools := append(append(append(append(baseTools, questionTool), todoTool, finishTool, checkpointTool, messageUserTool), bgCancelTool, bgAwaitTool, bgCheckTool), widgetSetTool, widgetListTool, widgetLintTool, widgetReadTool, widgetEditTool, useSkillTool, sessionHistoryTool, exploreTool, inspectImagesTool, invokeSubagentTool, sendMessageTool, awaitSubagentsTool, manageSubagentsTool, swarmTool, postMessageTool, readBoardTool, swarmWaitTool, swarmPlanTool)
	if !isChildSessionKind(w.snap.sessionKind) && !isAppBuilderSession(w.snap.sessionKind) {
		allTools = append(allTools, &tools.GoalTool{Host: w})
	}
	if isAppBuilderSession(w.snap.sessionKind) && strings.TrimSpace(w.snap.appID) != "" {
		appBridge := newAppToolBridge(w)
		allTools = append(allTools,
			tools.NewAppStageTool(appBridge),
			tools.NewAppManifestSetTool(appBridge),
			tools.NewAppBackendTestTool(appBridge),
			tools.NewAppFrontendLintTool(appBridge),
			tools.NewAppDeployTool(appBridge),
			tools.NewAppServerLogsTool(appBridge),
		)
	}
	w.reg = core.NewRegistry(allTools...)

	if w.env.store != nil {
		header, err := w.env.store.readWALHeader(w.env.actorID)
		if err != nil || header == nil {
			return fmt.Errorf("execution recovery record unavailable")
		}
		scope := executionHash(fmt.Sprintf("%s:%d:%d:%s", w.env.actorID, header.TurnIndex, header.StartedAt, header.ExecutionScope))
		// Note: recordedTool intentionally does not implement
		// core.ToolConcurrencyClassifier so crash-recovery execution receipts
		// stay strictly serialized per scope directory, while unwrapped
		// read-only tools run in full parallel waves.
		var onUnknownExec func(jobID string)
		if w.snap.resume && !isChildSessionKind(w.snap.sessionKind) && w.snap.goalActive && !w.snap.goalWrapUp {
			onUnknownExec = w.noteGoalResumeCrashLockout
		}
		for _, name := range []string{"bash", "run_code", "write", "edit"} {
			if tool, ok := w.reg[name]; ok {
				w.reg[name] = &recordedTool{Tool: tool, root: w.env.store.rootDir(), sid: w.env.actorID, scope: scope, cwd: w.sessionCWD, onUnknownExecution: onUnknownExec, redactResult: w.redactToolResult}
			}
		}
	}

	initTools := w.effectiveRegistry()

	initParts, _, initRules := w.buildSystemPromptPartsWithRules(cfg, w.snap.options, brainDir, w.swarmScratchDir)
	w.pathRuleMatcher.UpdateRules(initRules.PathRules)
	w.agent = core.NewAgent(w.client, w.modelToUse, initParts.Static, initTools)
	w.agent.SystemDynamic = initParts.Dynamic
	defer w.agent.CancelSpeculativeFold()
	w.agent.SessionID = w.env.actorID
	w.agent.CacheKey = rootCacheKey
	w.agent.TurnIndex = w.snap.turnIndex
	w.agent.PersistentTurns = true
	if isChildSessionKind(w.snap.sessionKind) {
		w.agent.CompletionTool = ""
		w.agent.TalkMode = false
		w.agent.DisableCheckpointTool = isSwarmMonitorProfile(w.snap.agentRole, w.snap.agentProfile, w.snap.skills)
		w.agent.MaxRateLimitRetries = 3
	} else {
		w.agent.CompletionTool = modeCompletionTool(w.skillEff.Mode)
		w.agent.TalkMode = w.skillEff.Mode == "talk"
		w.agent.DisableCheckpointTool = false
	}
	if w.env.swarms != nil {
		swarmID := w.snap.swarmID
		if swarmID == "" && w.snap.sessionKind != SessionKindSubagent {
			swarmID = w.env.actorID
		}
		if w.snap.sessionKind == SessionKindSwarmWorker || w.snap.skills["swarm"].Active || w.env.swarms.getActor(swarmID) != nil {
			leaseEpoch := w.snap.swarmLeaseEpoch
			w.agent.OnNaturalStop = func(ctx context.Context, _ provider.Message) (string, bool) {
				return w.env.swarms.OnTurnNaturalStop(ctx, swarmID, w.env.actorID, leaseEpoch)
			}
		}
	}
	if w.env.subagents != nil || (!isChildSessionKind(w.snap.sessionKind) && w.snap.goalActive) {
		w.agent.CompactionExtraContext = func() string {
			var parts []string
			if w.env.subagents != nil {
				if sub := strings.TrimSpace(w.env.subagents.FormatCompactionSnapshot(w.env.actorID)); sub != "" {
					parts = append(parts, sub)
				}
			}
			if !isChildSessionKind(w.snap.sessionKind) && w.snap.goalActive {
				if gResp, err := w.HandleGoalTool(w.ctx, tools.GoalToolRequest{Op: "get"}); err == nil && gResp.Details != nil {
					if obj, _ := gResp.Details["objective"].(string); obj != "" {
						var gb strings.Builder
						gb.WriteString("Active Goal Mode Objective: " + obj + "\n")
						if criteria, _ := gResp.Details["completion_criteria"].([]string); len(criteria) > 0 {
							gb.WriteString("Completion criteria:\n")
							for i, c := range criteria {
								fmt.Fprintf(&gb, "%d. %s\n", i+1, c)
							}
						}
						if notes, _ := gResp.Details["progress_notes"].([]string); len(notes) > 0 {
							gb.WriteString("Progress checkpoints:\n")
							for _, n := range notes {
								gb.WriteString("- " + n + "\n")
							}
						}
						parts = append(parts, strings.TrimSpace(gb.String()))
					}
				}
			}
			return strings.Join(parts, "\n\n")
		}
	}
	if !w.snap.compact && !isChildSessionKind(w.snap.sessionKind) {
		w.agent.OnPostCompactionReminder = w.requestGoalPostCompactionReanchor
	}
	w.agent.Reasoning = w.snap.options.Effort
	w.agent.BeforeRequest = w.beforeRequest
	w.agent.MaxTokens = maxOutputTokens(w.modelInfo)
	w.agent.SetBaseMsgIdx(w.snap.hotBaseMsgIdx)
	if len(w.snap.messages) > 0 {
		w.agent.SetMessages(w.snap.messages)
	}
	w.agent.SeedCost(w.snap.usage)
	w.agent.SeedCompactionState(w.snap.compaction)
	w.agent.SeedCacheBaseline(w.snap.cacheBaseline)
	if len(w.skillEpoch.Entries) > 0 {
		w.skillMu.Lock()
		curFP := SnapshotEffectiveSkills(w.skillEff).Fingerprint
		prevFP := w.skillEpoch.Entries[len(w.skillEpoch.Entries)-1].Fingerprint
		w.skillMu.Unlock()
		if curFP != prevFP {
			w.agent.NotePrefixShift()
		}
	}
	w.agent.OnReadLedgerReset = ft.ResetReadLedger
	w.agent.OnCacheMissAnomaly = w.onCacheMissAnomaly
	w.agent.BeforeToolExecute = w.approveTool
	w.syncSecretRedactors()
	// Ephemeral <skill> prefix: anchored once per compaction epoch via
	// SkillEpochState on Turn 1 / post-compaction so earlier turns stay
	// byte-identical for KV caching and mid-epoch skill changes emit only
	// append-only <skill-update> deltas. Never persisted into session history.
	w.agent.RequestMessages = func(msgs []provider.Message) []provider.Message {
		w.skillMu.Lock()
		defer w.skillMu.Unlock()
		return InjectSkillsEpoch(&w.skillEpoch, msgs, w.skillEff)
	}
	if w.lastPersistedModel == "" {
		w.lastPersistedModel = w.snap.lastModel
	}
	w.agent.LastModel = w.snap.lastModel
	w.agent.CheckpointNudgeExtra = w.stateSectionsText
	w.agent.ModelSwitchExtra = w.modelSwitchExtraText
	w.agent.OnMessageAppended = w.onMessageAppended
	w.agent.OnCompactionState = w.onCompactionState
	w.agent.OnUsage = w.onUsage
	w.agent.AutoCompact = w.autoCompact
	if w.snap.context == nil {
		if est := estimateContext(w.agent, w.modelInfo); est != nil {
			w.sendInbox(walAppendMsg{ev: walEvent{Type: walTypeUsage, Context: est}})
		}
	}

	// v1 turnPrompt parity: the date system directive is prepended to the
	// opening prompt (and persisted via LastDate, so it fires once per change —
	// not on every turn). Without this the model never learns the date. Mode
	// is not announced here: the per-mode system prompt is the single source
	// of truth for the active mode (LastMode is still tracked for the wire).
	sysBlock := buildTurnSystemDirectives(&w.snap, time.Now())
	if !w.snap.compact && !isChildSessionKind(w.snap.sessionKind) {
		if w.snap.goalInitReminder != "" {
			if sysBlock == "" {
				sysBlock = w.snap.goalInitReminder
			} else {
				sysBlock = sysBlock + "\n\n" + w.snap.goalInitReminder
			}
		}
		if w.snap.goalActive && !w.snap.goalWrapUp && w.snap.compaction != nil && w.snap.compaction.Count > 0 {
			if reanchor := w.requestGoalPostCompactionReanchor(w.snap.compaction.Count); reanchor != "" {
				if sysBlock == "" {
					sysBlock = reanchor
				} else {
					sysBlock = sysBlock + "\n\n" + reanchor
				}
			}
		}
	}
	w.sendInbox(walAppendMsg{ev: walEvent{Type: walTypeMeta, LastDate: w.snap.lastDate, LastMode: w.snap.lastMode}})
	sink := func(ev core.AgentEvent) { w.handleEvent(ev) }
	if w.snap.compact {
		w.handleEvent(core.EvToolProgress{Text: "Compacting older context…"})
		return w.runManualCompact(func(string) {
			w.heartbeat()
			w.extendProviderWaitThrottled()
		})
	}
	turnCtx, cancelTurn := context.WithCancel(w.ctx)
	defer cancelTurn()
	w.fatalMu.Lock()
	w.turnCancel = cancelTurn
	w.fatalMu.Unlock()
	var turnErr error
	if w.snap.resume || w.snap.seeded {
		// Resume: no new user message — the fused transcript (disk + WAL
		// replay) already holds everything; Continue picks up the pending
		// assistant/tool loop where it died. Same turn index (numbering
		// never advances for a turn that never ended).
		// Seeded (discard&resend): the actor persisted the new user row in
		// the same commit as the tail cut — Continue answers it in place.
		turnErr = w.agent.Continue(turnCtx, sink)
	} else {
		fullPrompt, images := buildTurnPrompt(w.snap.attachments, w.snap.prompt, w.snap.attachIDs, w.snap.options.Mode)
		if secHint := buildSecretHintReminder(fullPrompt, w.env.secrets); secHint != "" {
			if sysBlock == "" {
				sysBlock = secHint
			} else {
				sysBlock = sysBlock + "\n\n" + secHint
			}
		}
		if sysBlock != "" {
			if fullPrompt == "" {
				fullPrompt = sysBlock
			} else {
				fullPrompt = sysBlock + "\n\n" + fullPrompt
			}
		}
		meta := attachmentMessageMeta(w.snap.prompt, w.snap.attachIDs, w.snap.attachments)
		if meta == nil {
			meta = make(map[string]string)
		}
		for k, v := range w.snap.promptMeta {
			meta[k] = v
		}
		// Mark the opening row: the <skill> prefix is injected before its
		// text at REQUEST time (RequestMessages hook) and never persisted.
		markTurnPrompt(meta)
		turnErr = w.agent.PromptWithMeta(turnCtx, fullPrompt, images, meta, sink)
	}
	if fatal := w.fatalTurnErr(); fatal != nil {
		turnErr = fatal
	}
	// Skill activations land in the session record immediately (see
	// RecordSkillUse); turn-end bookkeeping (once deactivation, artifact
	// drop, marker reset) is the actor's job in finishTurn.
	// Final balloon computed here; the actor appends it at finish.
	if b := finishTurnTracking(w.tfc, -1); b != nil {
		w.sendInbox(turnBalloonMsg{balloon: *b})
	}
	// Auto-title in background (fire-and-forget goroutine, gen-guarded).
	// Child/worker sessions keep their explicit role title and never auto-title.
	if !cfg.Settings.NoAutoTitle && !isChildSessionKind(w.snap.sessionKind) && w.ctx.Err() == nil && turnErr == nil {
		go w.maybeAutoTitle()
	}
	return turnErr
}

func (w *turnBridge) emit(ev any) {
	if w.env.inbox != nil {
		w.sendInbox(workerEmitMsg{gen: w.snap.gen, event: ev})
	} else if w.env.emit != nil {
		w.env.emit(ev)
	}
}

// State and stream delivery applies backpressure until the actor exits.
// Work cancellation cannot discard the partial transcript or its finalizer.
// stamp tags worker mail with the spawn epoch so the actor can drop mail
// from orphaned incarnations (report item 1).
func (w *turnBridge) stamp(payload any) Envelope {
	return Envelope{Payload: payload, Epoch: w.snap.epoch}
}

func (w *turnBridge) sendInbox(payload any) {
	if w.env.inbox == nil {
		return
	}
	// Stamp the turn generation onto worker-mail payloads that carry
	// transcript state: the actor's epoch gate cannot see a same-epoch
	// zombie (quarantine recovery bumps gen, not epoch), so these must
	// carry gen themselves (B1).
	switch p := payload.(type) {
	case walAppendMsg:
		p.gen = w.snap.gen
		payload = p
	case turnBalloonMsg:
		p.gen = w.snap.gen
		payload = p
	}
	// Work cancellation must not discard the partial transcript or finalizer.
	select {
	case w.env.inbox <- w.stamp(payload):
	case <-w.env.done:
	}
}

// heartbeat sends a non-blocking liveness ping for the current gen.
func (w *turnBridge) heartbeat() {
	if w.env.inbox == nil {
		return
	}
	select {
	case w.env.inbox <- w.stamp(workerHeartbeatMsg{gen: w.snap.gen}):
	default:
	}
}

// declareWait publishes an expected blocking window to the actor (V2-001):
// the watchdog must not treat silence INSIDE a declared operation (provider
// request incl. retry backoff, foreground tool execution) as failure — the
// operation's own deadline bounds it. A zero until clears the declaration
// (operation finished). Stamped with the turn generation.
func (w *turnBridge) declareWait(op string, until time.Time) {
	if w.env.inbox == nil {
		return
	}
	var ms int64
	if !until.IsZero() {
		ms = until.UnixMilli()
		if op == "provider" {
			w.lastWaitExtendMs.Store(time.Now().UnixMilli())
		} else {
			w.lastWaitExtendMs.Store(0)
		}
	} else {
		w.lastWaitExtendMs.Store(0)
	}
	select {
	case w.env.inbox <- w.stamp(workerWaitMsg{gen: w.snap.gen, op: op, until: ms}):
	case <-w.env.done:
	}
}

func (w *turnBridge) extendProviderWaitThrottled() {
	now := time.Now().UnixMilli()
	throttleMs := int64(2000)
	if quarter := int64(tuneWaitProvider / (4 * time.Millisecond)); quarter > 0 && quarter < throttleMs {
		throttleMs = quarter
	}
	if now-w.lastWaitExtendMs.Load() >= throttleMs {
		w.declareWait("provider", time.Now().Add(tuneWaitProvider))
	}
}

// recordView builds a minimal record for payload helpers (workspace-gated
// error path only).
func (w *turnBridge) recordView() *SessionRecord {
	return &SessionRecord{
		ID: w.env.actorID, CWD: w.snap.cwd, Title: "", Model: w.modelToUse, Status: "running",
		SessionKind: w.snap.sessionKind, AppID: w.snap.appID, Skills: cloneSkillsMap(w.snap.skills),
		Messages: w.snap.messages, Attachments: w.snap.attachments, Options: w.snap.options,
		Usage: w.snap.usage, Context: w.snap.context,
		HotBaseTurn: w.snap.hotBaseTurn, HotBaseMsgIdx: w.snap.hotBaseMsgIdx,
		TotalTurns: max(w.snap.totalTurns, w.snap.turnIndex), TotalMsgs: w.snap.hotBaseMsgIdx + len(w.snap.messages),
	}
}

// workerRefreshError signals a non-retryable actor persistence failure to the
// worker on workerRefreshMsg.Reply so PersistentTurns terminates cleanly with
// the storage error instead of spinning in retry backoff.
type workerRefreshError struct {
	err error
}

const gatewayModelRetryInterval = 30 * time.Second

func (w *turnBridge) now() time.Time {
	if w.nowFunc != nil {
		return w.nowFunc()
	}
	return time.Now()
}

func (w *turnBridge) canRetryModelFetch() bool {
	w.modelMu.RLock()
	last := w.lastModelFetch
	w.modelMu.RUnlock()
	if last.IsZero() {
		return true
	}
	return w.now().Sub(last) >= gatewayModelRetryInterval
}

func (w *turnBridge) noteModelFetch() {
	ts := w.now()
	w.modelMu.Lock()
	w.lastModelFetch = ts
	w.modelMu.Unlock()
}

var errGoalResumeScopeLockout = errors.New("goal resume turn locked out by interrupted execution scope")

func (w *turnBridge) noteGoalResumeCrashLockout(jobID string) {
	info := goalCrashLockoutInfo{lockedOut: true}
	info.jobIDs = appendUniqueNonEmpty(info.jobIDs, jobID)
	root := w.env.rootDir
	if root == "" && w.env.store != nil {
		root = w.env.store.rootDir()
	}
	if root != "" && jobID != "" {
		if st, err := runner.ReadState(runner.StatePath(root, jobID)); err == nil && st != nil && st.SessionID == w.env.actorID && st.JobID == jobID {
			if copyPartialLogToBrain(st) && !st.OutputReady {
				st.OutputReady = true
				_ = runner.WriteState(root, st)
			}
			if st.BrainPath != "" {
				if fi, serr := os.Stat(st.BrainPath); serr == nil && !fi.IsDir() {
					info.partialLogs = appendUniqueNonEmpty(info.partialLogs, st.BrainPath)
				}
			}
			if len(info.partialLogs) == 0 && st.LogPath != "" {
				if fi, serr := os.Stat(st.LogPath); serr == nil && !fi.IsDir() {
					info.partialLogs = appendUniqueNonEmpty(info.partialLogs, st.LogPath)
				}
			}
		}
		if len(info.partialLogs) == 0 {
			if outLog := findRunnerOutLog(root, w.env.actorID, jobID); outLog != "" {
				info.partialLogs = appendUniqueNonEmpty(info.partialLogs, outLog)
			}
		}
	}
	w.fatalMu.Lock()
	if w.goalCrashLockout == nil {
		cp := info
		w.goalCrashLockout = &cp
	} else {
		for _, j := range info.jobIDs {
			w.goalCrashLockout.jobIDs = appendUniqueNonEmpty(w.goalCrashLockout.jobIDs, j)
		}
		for _, p := range info.partialLogs {
			w.goalCrashLockout.partialLogs = appendUniqueNonEmpty(w.goalCrashLockout.partialLogs, p)
		}
	}
	w.fatalMu.Unlock()
	_ = w.failTurn(errGoalResumeScopeLockout)
}

func (w *turnBridge) failTurn(err error) error {
	if err == nil {
		return nil
	}
	w.fatalMu.Lock()
	if w.fatalErr == nil {
		w.fatalErr = err
	}
	cancel := w.turnCancel
	w.fatalMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return err
}

func (w *turnBridge) fatalTurnErr() error {
	w.fatalMu.Lock()
	defer w.fatalMu.Unlock()
	return w.fatalErr
}

// ---- agent hooks (all run on the worker goroutine) ----

func (w *turnBridge) beforeRequest(requestCtx context.Context) error {
	// V2-001: the provider request (first-token delay, streaming gaps,
	// retry backoff) is a declared wait with its own deadline — silence
	// inside it must not be judged as a wedged worker.
	w.declareWait("provider", time.Now().Add(tuneWaitProvider))
	return w.refreshFromActor(requestCtx, true)
}

func (w *turnBridge) refreshFromActor(requestCtx context.Context, allowSteer bool) error {
	if w.env.inbox == nil {
		return nil
	}
	var workerDone <-chan struct{}
	if w.ctx != nil {
		workerDone = w.ctx.Done()
	}
	// Refresh model/options/system/tools from the actor (round-trip with
	// timeout). Stale gen or cancelled ctx aborts the request.
	type refresh struct {
		model   string
		options SessionOptions
	}
	reply := make(chan any, 1)
	select {
	case w.env.inbox <- w.stamp(workerRefreshMsg{gen: w.snap.gen, allowSteer: allowSteer, Reply: reply}):
	case <-requestCtx.Done():
		return requestCtx.Err()
	case <-workerDone:
		return context.Canceled
	}
	var rf refresh
	select {
	case r := <-reply:
		if rerr, ok := r.(workerRefreshError); ok {
			err := rerr.err
			if err == nil {
				err = fmt.Errorf("storage write failed")
			}
			return w.failTurn(fmt.Errorf("session storage unavailable: %w", err))
		}
		rr, ok := r.(workerRefreshResult)
		if !ok || rr.stale {
			return context.Canceled
		}
		rf.model, rf.options = rr.model, rr.options
		w.snap.options = rr.options
		w.snap.jailed = rr.jailed
		w.snap.goalActive = rr.goalActive
		w.snap.goalWrapUp = rr.goalWrapUp
		if rr.swarmID != "" {
			w.snap.swarmID = rr.swarmID
		}
		w.grantsMu.Lock()
		w.sessionGrants = append([]tools.PermissionRule(nil), rr.sessionGrants...)
		w.grantsMu.Unlock()
		w.snap.skills = rr.skills // complete skill snapshot from the actor
		if err := w.resolveSkillPolicy(); err != nil {
			return err
		}
		w.syncSwarmScratchDir()
		w.applySandboxSkillPolicy()
		if len(rr.context) > 0 {
			w.agent.SetMessages(append(w.agent.History(), rr.context...))
			for _, m := range rr.context {
				if m.Role != provider.RoleUser {
					continue
				}
				// Skill-deactivation, synthetic Goal Mode reminders, and model-switch
				// handoffs are model-facing runtime context: never render fake chat bubbles.
				if m.Meta[skillNoticeMetaKey] != "" || m.Meta["goal_delivery"] != "" || m.Meta["model_switch"] != "" {
					continue
				}
				w.handleEvent(core.EvUserMessage{Message: m})
			}
		}
	case <-requestCtx.Done():
		return requestCtx.Err()
	case <-workerDone:
		return context.Canceled
	}
	curInfo, _ := w.curModel()
	targetModel := rf.model
	if targetModel == "" {
		targetModel = curInfo.ID
	}
	modelChanged := rf.model != "" && rf.model != curInfo.ID
	shouldRetryUnknownWindow := !modelChanged && curInfo.ContextWindow == 0 && strings.TrimSpace(w.cfg.GatewayURL) != "" && w.canRetryModelFetch()
	if modelChanged || shouldRetryUnknownWindow {
		fetched := gatewayModel(requestCtx, w.cfg.GatewayURL, w.cfg.DaemonToken, targetModel)
		w.noteModelFetch()
		if modelChanged || fetched.ContextWindow > 0 || fetched.MaxOutput > 0 || fetched.PriceInput > 0 || fetched.PriceOutput > 0 || len(fetched.ReasoningLevelMap) > 0 {
			curInfo = fetched
		}
	}
	requestModel := curInfo
	if rf.options.Effort != "none" {
		requestModel.Reasoning = true
	}
	w.modelMu.Lock()
	w.modelInfo = curInfo
	w.modelToUse = curInfo.ID
	w.modelMu.Unlock()
	if strings.TrimSpace(w.cfg.GatewayURL) != "" || w.client == nil {
		apiBase := gatewayAPIBase(w.cfg.GatewayURL)
		w.client = w.wrapClient(provider.NewGatewayAnthropic(w.cfg.APIKey, apiBase, requestModel))
	}
	w.agent.Client, w.agent.Model, w.agent.Reasoning = w.client, curInfo.ID, rf.options.Effort
	if modelChanged && w.agent != nil {
		w.agent.NotePrefixShift()
	}
	w.agent.MaxTokens = maxOutputTokens(curInfo)
	var liveCfg *DaemonConfig
	if w.env.cfg != nil {
		liveCfg = w.env.cfg.load()
	}
	var cfg DaemonConfig
	if liveCfg != nil {
		cfg = *liveCfg
	} else {
		cfg = w.cfg
	}
	if w.exploreTool != nil {
		w.exploreTool.Client = w.newSubagentClient(requestModel)
		w.exploreTool.Model = w.modelToUse
		w.exploreTool.Reasoning = rf.options.Effort
		w.exploreTool.MaxTokens = maxOutputTokens(w.modelInfo)
		w.exploreTool.ContextWindow = w.modelInfo.ContextWindow
		w.exploreTool.AutoCompactThreshold = cfg.Settings.AutoCompactThreshold
	}
	if w.inspectImagesTool != nil {
		w.inspectImagesTool.Client = w.newSubagentClient(curInfo)
		w.inspectImagesTool.Model = curInfo.ID
		w.inspectImagesTool.ModelInfo = curInfo
		w.inspectImagesTool.MaxTokens = maxOutputTokens(curInfo)
	}
	brainDir := w.brainDir
	if w.env.brainDir != nil {
		brainDir = w.env.brainDir(w.env.actorID)
	}
	effReg := w.effectiveRegistry()
	if w.execScriptTool != nil {
		w.execScriptTool.ReadOnlyMode = w.isExecScriptReadOnly()
	}
	parts, _, ruleRes := w.buildSystemPromptPartsWithRules(cfg, rf.options, brainDir, w.swarmScratchDir)
	if w.pathRuleMatcher != nil {
		w.pathRuleMatcher.UpdateRules(ruleRes.PathRules)
	}
	w.agent.SetSystemParts(parts.Static, parts.Dynamic)
	w.agent.SetTools(effReg)
	w.syncSecretRedactors()
	if isChildSessionKind(w.snap.sessionKind) {
		w.agent.CompletionTool = ""
		w.agent.TalkMode = false
		w.agent.DisableCheckpointTool = isSwarmMonitorProfile(w.snap.agentRole, w.snap.agentProfile, w.snap.skills)
	} else {
		w.agent.CompletionTool = modeCompletionTool(w.skillEff.Mode)
		w.agent.TalkMode = w.skillEff.Mode == "talk"
		w.agent.DisableCheckpointTool = false
	}
	return nil
}

// sessionSwarmID resolves the Swarm ID for any session participating in a
// Swarm: workers carry swarmID directly; coordinators use their own sessionID
// whenever the "swarm" skill is active, the effective skill policy enables
// the swarm tool, or a swarm actor already exists for sessionID.
func sessionSwarmID(
	sessionID string,
	sessionKind string,
	swarmID string,
	activeSkills map[string]skills.SessionSkill,
	eff *skills.Effective,
	swarms *swarmSupervisor,
) string {
	if sessionKind == SessionKindSubagent {
		return ""
	}
	if id := strings.TrimSpace(swarmID); id != "" {
		return id
	}
	if sessionID == "" {
		return ""
	}
	isSwarmCoord := activeSkills["swarm"].Active ||
		(eff != nil && eff.ToolDecision("swarm") != skills.PolicyDeny) ||
		(swarms != nil && swarms.getActor(sessionID) != nil)
	if !isSwarmCoord {
		return ""
	}
	return sessionID
}

// resolveSwarmScratchDir ensures and returns the shared per-swarm scratch
// directory for any Swarm participant, or "" for non-Swarm / purged sessions.
func resolveSwarmScratchDir(
	swarms *swarmSupervisor,
	sessionID string,
	sessionKind string,
	swarmID string,
	activeSkills map[string]skills.SessionSkill,
	eff *skills.Effective,
) string {
	if swarms == nil {
		return ""
	}
	id := sessionSwarmID(sessionID, sessionKind, swarmID, activeSkills, eff, swarms)
	if id == "" {
		return ""
	}
	return swarms.SwarmScratchDir(id)
}

// passiveSwarmScratchDir computes the shared per-swarm scratch path without
// creating directories on disk (safe for read-only filters and debug previews).
func passiveSwarmScratchDir(
	rootDir string,
	sessionID string,
	sessionKind string,
	swarmID string,
	activeSkills map[string]skills.SessionSkill,
	eff *skills.Effective,
	swarms *swarmSupervisor,
) string {
	if rootDir == "" {
		return ""
	}
	id := sessionSwarmID(sessionID, sessionKind, swarmID, activeSkills, eff, swarms)
	if id == "" {
		return ""
	}
	return swarmScratchDir(rootDir, id)
}

func (w *turnBridge) syncSwarmScratchDir() string {
	dir := resolveSwarmScratchDir(
		w.env.swarms,
		w.env.actorID,
		w.snap.sessionKind,
		w.snap.swarmID,
		w.snap.skills,
		&w.skillEff,
	)
	if dir != "" {
		_ = os.MkdirAll(dir, 0o700)
		if w.sandbox != nil {
			w.sandbox.AllowScratch(dir)
		}
		if w.tfc != nil {
			w.tfc.addScratchDir(dir)
		}
	}
	w.swarmScratchDir = dir
	return dir
}

func (w *turnBridge) buildSystemPrompt(cfg DaemonConfig, opts SessionOptions, brainDir, swarmScratchDir string) string {
	parts, _, _ := w.buildSystemPromptPartsWithRules(cfg, opts, brainDir, swarmScratchDir)
	return parts.Combined()
}

func (w *turnBridge) buildSystemPromptPartsWithRules(cfg DaemonConfig, opts SessionOptions, brainDir, swarmScratchDir string) (SystemPromptParts, SystemDynamicSnapshot, rules.Result) {
	w.grantsMu.RLock()
	grants := append([]tools.PermissionRule(nil), w.sessionGrants...)
	w.grantsMu.RUnlock()
	promptBrainDir := brainDir
	if isAppBuilderSession(w.snap.sessionKind) {
		// App Builder works strictly inside its own isolated app directory without
		// bash/run_code; omit generic brainInstructions so the model is never
		// tempted to inspect ~/.indirect-code/brain.
		promptBrainDir = ""
	}
	parts, snap, ruleRes := BuildSystemPromptPartsWithRules(cfg, w.sessionCWD, opts, promptBrainDir, swarmScratchDir, w.env.rootDir, w.env.plugins, w.mcpPromptSection, grants...)
	if isAppBuilderSession(w.snap.sessionKind) && strings.TrimSpace(w.snap.appID) != "" && w.env.appsSup != nil {
		liveStatus, liveErr, _ := w.env.appsSup.RuntimeSnapshot(w.snap.appID)
		if appCtx := buildAppBuilderContext(w.env.appsSup.store, w.snap.appID, liveStatus, liveErr); appCtx != "" {
			parts.Dynamic += appCtx
			snap.Sections = append(snap.Sections, SystemDynamicSection{Key: "app_builder_context", Content: appCtx})
			snap.Fingerprint = fingerprintDynamicSections(snap.Sections)
			parts.DynamicFingerprint = snap.Fingerprint
		}
	}
	if w.snap.sessionKind != SessionKindSwarmWorker {
		return parts, snap, ruleRes
	}
	memberName := w.snap.agentName
	owner := w.snap.addedBy
	title := ""
	if w.env.swarms != nil {
		if ref, ok := w.env.swarms.MemberIdentity(w.env.actorID); ok {
			if ref.MemberName != "" {
				memberName = ref.MemberName
			}
			if ref.AddedBy != "" {
				owner = ref.AddedBy
			}
			title = ref.Title
		}
	}
	if memberName == "" {
		memberName = "worker"
	}
	if owner == "" {
		owner = swarmRoleCoordinator
	}
	var hdr strings.Builder
	fmt.Fprintf(&hdr, "\n### Swarm Worker Identity\nYou are %s, one agent in a swarm working together on one task.", memberName)
	if title != "" {
		fmt.Fprintf(&hdr, " Swarm: %q.", title)
	}
	fmt.Fprintf(&hdr, " Your owner is @%s.\n", owner)
	hdrText := hdr.String()
	parts.Dynamic += hdrText
	snap.Sections = append(snap.Sections, SystemDynamicSection{Key: "swarm_worker_identity", Content: hdrText})
	snap.Fingerprint = fingerprintDynamicSections(snap.Sections)
	parts.DynamicFingerprint = snap.Fingerprint
	return parts, snap, ruleRes
}

func (w *turnBridge) effectivePermissionRules() []tools.PermissionRule {
	var global []tools.PermissionRule
	hasLiveCfg := false
	if w.env.cfg != nil {
		if liveCfg := w.env.cfg.load(); liveCfg != nil {
			global = liveCfg.Settings.PermissionRules
			hasLiveCfg = true
		}
	}
	if !hasLiveCfg && len(w.cfg.Settings.PermissionRules) > 0 {
		global = w.cfg.Settings.PermissionRules
	}
	w.grantsMu.RLock()
	grants := w.sessionGrants
	if len(grants) == 0 && len(global) == 0 {
		w.grantsMu.RUnlock()
		return nil
	}
	out := make([]tools.PermissionRule, 0, len(grants)+len(global))
	out = append(out, grants...)
	w.grantsMu.RUnlock()
	out = append(out, global...)
	return out
}

func (w *turnBridge) allowNestedAgentsRead(resolvedPath, rootDir string) bool {
	permRules := w.effectivePermissionRules()
	if len(permRules) == 0 {
		return true
	}
	eff, _ := tools.MatchRules(permRules, "fs_read", resolvedPath, rootDir)
	return eff != "deny"
}

func (w *turnBridge) newNestedAgentsTracker() *tools.NestedAgentsTracker {
	if w.sessionCWD == "" || canonicalSessionMode(w.snap.options.Mode) != "agentic" {
		return nil
	}
	nestedAgents := tools.NewNestedAgentsTracker(w.sessionCWD)
	nestedAgents.AllowRead = w.allowNestedAgentsRead
	nestedAgents.MarkSeenKeys(w.snap.seenNestedAgents)
	return nestedAgents
}

func (w *turnBridge) liveGuardPolicies() (string, string) {
	if w != nil && isAppBuilderSession(w.snap.sessionKind) {
		return "deny", "deny"
	}
	if w != nil && w.env.cfg != nil {
		if cfg := w.env.cfg.load(); cfg != nil {
			return tools.NormalizeGuardPolicy(cfg.Settings.SensitiveDaemonReadPolicy),
				tools.NormalizeGuardPolicy(cfg.Settings.ShellPipeToInterpreterPolicy)
		}
	}
	if w != nil {
		return tools.NormalizeGuardPolicy(w.cfg.Settings.SensitiveDaemonReadPolicy),
			tools.NormalizeGuardPolicy(w.cfg.Settings.ShellPipeToInterpreterPolicy)
	}
	return "ask", "ask"
}

func (w *turnBridge) liveAccessMode() string {
	if w != nil && w.sandbox != nil {
		if mode, ok := w.sandbox.InteractiveAccessMode(); ok && mode != "" {
			return mode
		}
	}
	return effectiveSessionAccess(w.snap.options.Access, w.snap.jailed)
}

func (w *turnBridge) syncLiveAccessFromOutcome(out approvalOutcome) {
	if w == nil || w.sandbox == nil || !out.hasPolicySync {
		return
	}
	if out.accessMode != "" {
		w.sandbox.SetInteractivePolicy(out.accessMode, out.effectiveRules)
		if w.sandbox.ProjectReadOnly() || isAppBuilderSession(w.snap.sessionKind) {
			w.sandbox.Lock()
		}
	} else {
		w.sandbox.UpdateRules(out.effectiveRules)
	}
	w.sandbox.SetGuardPolicies(out.sensitiveDaemonReadPolicy, out.shellPipeToInterpreterPolicy)
}

func (w *turnBridge) syncSandboxInteractivePolicy() {
	if w.sandbox == nil {
		return
	}
	effAccess := effectiveSessionAccess(w.snap.options.Access, w.snap.jailed)
	w.sandbox.SetInteractivePolicy(effAccess, w.effectivePermissionRules())
	sensitiveReadPol, shellPipePol := w.liveGuardPolicies()
	w.sandbox.SetGuardPolicies(sensitiveReadPol, shellPipePol)
}

func (w *turnBridge) applySandboxSkillPolicy() {
	if w.sandbox == nil {
		return
	}
	ro := w.snap.forceReadOnly || (w.skillEff.ToolDecision("write") == skills.PolicyDeny && w.skillEff.ToolDecision("edit") == skills.PolicyDeny)
	w.sandbox.SetProjectReadOnly(ro)
	w.syncSandboxInteractivePolicy()
	if ro || isAppBuilderSession(w.snap.sessionKind) || effectiveSessionJailed(w.snap.options.Access, w.snap.jailed) {
		w.sandbox.Lock()
	} else {
		w.sandbox.Unlock()
	}
	readDenied := w.skillEff.ToolDecision("read") == skills.PolicyDeny &&
		w.skillEff.ToolDecision("inspect_images") == skills.PolicyDeny &&
		w.skillEff.ToolDecision("glob") == skills.PolicyDeny &&
		w.skillEff.ToolDecision("search") == skills.PolicyDeny &&
		w.skillEff.ToolDecision("inspect") == skills.PolicyDeny
	netDenied := w.skillEff.ToolDecision("fetch_url") == skills.PolicyDeny &&
		w.skillEff.ToolDecision("web_search") == skills.PolicyDeny
	if readDenied || netDenied {
		var perms tools.PermissionSet
		brainDir := w.brainDir
		if w.env.brainDir != nil {
			brainDir = w.env.brainDir(w.env.actorID)
		}
		if !readDenied {
			if w.sessionCWD != "" {
				perms.FS.Read = append(perms.FS.Read, w.sessionCWD)
			}
			if brainDir != "" {
				perms.FS.Read = append(perms.FS.Read, brainDir)
			}
			if w.swarmScratchDir != "" {
				perms.FS.Read = append(perms.FS.Read, w.swarmScratchDir)
			}
			if w.mcpCacheDir != "" {
				perms.FS.Read = append(perms.FS.Read, w.mcpCacheDir)
			}
			if w.pdfCacheDir != "" {
				perms.FS.Read = append(perms.FS.Read, w.pdfCacheDir)
			}
		}
		if !ro {
			if w.sessionCWD != "" {
				perms.FS.Write = append(perms.FS.Write, w.sessionCWD)
			}
		}
		if brainDir != "" {
			perms.FS.Write = append(perms.FS.Write, brainDir)
		}
		if w.swarmScratchDir != "" {
			perms.FS.Write = append(perms.FS.Write, w.swarmScratchDir)
		}
		if !netDenied {
			perms.Net.Allow = []string{"*"}
		}
		perms.Bash.Mode = "ask"
		w.sandbox.SetPermissions(&perms)
	} else {
		w.sandbox.SetPermissions(nil)
	}
}

type casHydratingClient struct {
	inner provider.Client
	store *diskStore
}

func (c casHydratingClient) Name() string { return c.inner.Name() }

func (c casHydratingClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	if c.store != nil && c.store.cas != nil && len(req.Messages) > 0 {
		if hyd, err := c.store.cas.HydrateMessageImages(req.Messages); err == nil {
			req.Messages = hyd
		}
	}
	return c.inner.Stream(ctx, req)
}

func (w *turnBridge) wrapClient(c provider.Client) provider.Client {
	c = provider.WithHTTPClient(c, provider.NewHTTPClientWithProxy(w.cfg.Settings.Insecure, w.cfg.Settings.HTTPProxy))
	hooked := provider.WithPayloadHook(c, func(endpoint string, reqBody []byte, req provider.Request) {
		scrubbedRaw := scrubDebugJSONBase64(reqBody, defaultDebugBase64Threshold)
		scrubbedMsgs := scrubDebugMessages(req.Messages, defaultDebugBase64Threshold)
		ts := time.Now().UnixMilli()
		debugSystem := req.System
		if req.SystemDynamic != "" {
			if debugSystem != "" {
				debugSystem = debugSystem + "\n" + req.SystemDynamic
			} else {
				debugSystem = req.SystemDynamic
			}
		}
		debugPayload := SessionDebugPayload{
			TurnIndex:  w.snap.turnIndex,
			Step:       w.currentStep,
			Endpoint:   endpoint,
			Model:      req.Model,
			System:     debugSystem,
			Reasoning:  req.Reasoning,
			MaxTokens:  req.MaxTokens,
			SessionID:  w.env.actorID,
			Tools:      req.Tools,
			Messages:   scrubbedMsgs,
			RawPayload: scrubbedRaw,
			Timestamp:  ts,
		}
		if w.env.secrets != nil && w.env.secrets.Count() > 0 {
			debugPayload = redactDebugPayloadWithSecrets(debugPayload, w.env.secrets)
		}
		debugReq := recordSessionDebugPayload(w.env.actorID, debugPayload)

		w.emit(map[string]any{
			"type":      "agent_event",
			"hostId":    w.cfg.HostID,
			"sessionId": w.env.actorID,
			"event": map[string]any{
				"type":       "debug_llm_request",
				"turnIndex":  debugReq.TurnIndex,
				"step":       debugReq.Step,
				"endpoint":   debugReq.Endpoint,
				"model":      debugReq.Model,
				"system":     debugReq.System,
				"reasoning":  debugReq.Reasoning,
				"maxTokens":  debugReq.MaxTokens,
				"tools":      debugReq.Tools,
				"messages":   debugReq.Messages,
				"rawPayload": debugReq.RawPayload,
				"timestamp":  ts,
			},
		})
	})
	return casHydratingClient{inner: hooked, store: w.env.store}
}

func effectiveRootSessionID(snap workerSnapshot, actorID string) string {
	if id := strings.TrimSpace(snap.rootSessionID); id != "" {
		return id
	}
	if snap.sessionKind == SessionKindSwarmWorker {
		if id := strings.TrimSpace(snap.swarmID); id != "" {
			return id
		}
	}
	if id := strings.TrimSpace(snap.parentSessionID); id != "" {
		return id
	}
	return strings.TrimSpace(actorID)
}

func (w *turnBridge) setActiveApprovalTool(callID, toolName string, args json.RawMessage, callGrants []tools.PermissionRule) {
	w.activeToolMu.Lock()
	w.activeCallID = callID
	w.activeTool = toolName
	if len(args) > 0 {
		w.activeArgs = append(json.RawMessage(nil), args...)
	} else {
		w.activeArgs = nil
	}
	if callID != "" && len(callGrants) > 0 {
		if w.activeCallGrants == nil {
			w.activeCallGrants = map[string][]tools.PermissionRule{}
		}
		w.activeCallGrants[callID] = append([]tools.PermissionRule(nil), callGrants...)
	}
	merged := w.mergedActiveCallGrantsLocked()
	w.activeToolMu.Unlock()
	if w.sandbox != nil {
		w.sandbox.SetActiveCallGrants(merged)
	}
}

func (w *turnBridge) clearActiveApprovalToolForCall(callID string) {
	w.activeToolMu.Lock()
	if callID != "" && w.activeCallGrants != nil {
		delete(w.activeCallGrants, callID)
	}
	if callID == "" || w.activeCallID == callID {
		w.activeCallID = ""
		w.activeTool = ""
		w.activeArgs = nil
	}
	merged := w.mergedActiveCallGrantsLocked()
	w.activeToolMu.Unlock()
	if w.sandbox != nil {
		w.sandbox.SetActiveCallGrants(merged)
	}
}

func (w *turnBridge) clearActiveApprovalTool() {
	w.activeToolMu.Lock()
	w.activeCallID = ""
	w.activeTool = ""
	w.activeArgs = nil
	w.activeCallGrants = nil
	w.activeToolMu.Unlock()
	if w.sandbox != nil {
		w.sandbox.SetActiveCallGrants(nil)
	}
}

func (w *turnBridge) mergedActiveCallGrantsLocked() []tools.PermissionRule {
	if len(w.activeCallGrants) == 0 {
		return nil
	}
	var out []tools.PermissionRule
	for _, list := range w.activeCallGrants {
		out = append(out, list...)
	}
	return out
}

func (w *turnBridge) onMidExecApprovalWait(waiting bool) {
	if !waiting {
		// Human resolved a mid-execution prompt: refresh the declared foreground
		// tool wait window so the watchdog does not treat the resumed 10s window
		// as overdue.
		w.declareWait("tool", time.Now().Add(tools.AutoBackgroundAfter+2*tuneWatchEvery))
	}
}

func (w *turnBridge) midExecApprove(ctx context.Context, req tools.MidExecApprovalReq) (tools.MidExecApprovalResp, error) {
	if w.env.inbox == nil {
		return tools.MidExecApprovalResp{Decision: "deny"}, nil
	}
	if ctx.Err() != nil || w.ctx.Err() != nil {
		return tools.MidExecApprovalResp{Decision: "deny"}, context.Canceled
	}
	w.activeToolMu.Lock()
	baseCallID := w.activeCallID
	toolName := w.activeTool
	toolArgs := append(json.RawMessage(nil), w.activeArgs...)
	w.midExecSeq++
	seq := w.midExecSeq
	w.activeToolMu.Unlock()

	if toolName == "" {
		toolName = "bash"
	}
	redactedTarget := w.redactSecretString(req.Target)
	redactedReason := w.redactSecretString(req.Reason)
	if len(toolArgs) == 0 {
		raw, _ := json.Marshal(map[string]any{"capability": req.Capability, "target": redactedTarget})
		toolArgs = raw
	}
	var id string
	if baseCallID != "" {
		id = fmt.Sprintf("%s__rt%d", baseCallID, seq)
	} else {
		id = "rt_" + randomID8()
	}

	canAllowSession := req.CanAllowSession
	canAllowAlways := req.CanAllowAlways
	var propCopy *tools.PermissionRule
	if req.ProposedRule != nil {
		cp := *req.ProposedRule
		redPat := w.redactSecretString(cp.Pattern)
		cp.Label = w.redactSecretString(cp.Label)
		if redPat != cp.Pattern {
			// Never propose persisting a permission rule whose pattern contained a raw secret.
			propCopy = nil
			canAllowSession = false
			canAllowAlways = false
		} else {
			propCopy = &cp
		}
	}
	meta := &tools.ToolApprovalMeta{
		Capability:           req.Capability,
		Target:               redactedTarget,
		Reason:               redactedReason,
		Risk:                 req.Risk,
		AccessMode:           req.AccessMode,
		GuardKind:            req.GuardKind,
		SensitiveDaemonGuard: req.SensitiveDaemonGuard,
		ShellPipeGuard:       req.ShellPipeGuard,
		ProposedRule:         propCopy,
		CanAllowSession:      canAllowSession,
		CanAllowAlways:       canAllowAlways,
	}

	ch := make(chan approvalOutcome, 1)
	select {
	case w.env.inbox <- w.stamp(workerApprovalReqMsg{
		gen:     w.snap.gen,
		id:      id,
		callID:  id,
		tool:    toolName,
		args:    toolArgs,
		meta:    meta,
		midExec: true,
		reply:   ch,
	}):
	case <-ctx.Done():
		return tools.MidExecApprovalResp{Decision: "deny"}, ctx.Err()
	case <-w.ctx.Done():
		return tools.MidExecApprovalResp{Decision: "deny"}, w.ctx.Err()
	}

	select {
	case out := <-ch:
		if out.stale || ctx.Err() != nil || w.ctx.Err() != nil {
			return tools.MidExecApprovalResp{Decision: "deny"}, context.Canceled
		}
		if out.hasPolicySync {
			w.syncLiveAccessFromOutcome(out)
		} else if len(out.effectiveRules) > 0 && w.sandbox != nil {
			w.sandbox.UpdateRules(out.effectiveRules)
		}
		if !out.approved {
			return tools.MidExecApprovalResp{Decision: "deny"}, nil
		}
		dec := out.decision
		if dec == "" {
			dec = "once"
		}
		return tools.MidExecApprovalResp{
			Decision:    dec,
			GrantedRule: out.grantedRule,
		}, nil
	case <-ctx.Done():
		return tools.MidExecApprovalResp{Decision: "deny"}, ctx.Err()
	case <-w.ctx.Done():
		return tools.MidExecApprovalResp{Decision: "deny"}, w.ctx.Err()
	}
}

// approveTool blocks the worker until the human answers (or timeout/cancel).
// The actor moves to awaitingApproval and arms the 15-min timer; the reply
// arrives as approvalResponseMsg → the actor wakes this hook via the
// per-call channel.
func (w *turnBridge) approveTool(call provider.ToolCallBlock) (bool, string, json.RawMessage) {
	trace("worker.approve.enter", map[string]any{"sid": w.env.actorID, "tool": call.Name, "gen": w.snap.gen})
	if w.ctx.Err() != nil {
		return false, "Turn cancelled", nil
	}
	canonArgs, canonErr := canonicalizeToolArgsForTool(call.Name, call.Arguments)
	if canonErr != nil {
		return false, fmt.Sprintf("invalid tool arguments: %v", canonErr), nil
	}
	call.Arguments = canonArgs
	// File mutations invalidate the exact-duplicate bg guard for jobs
	// started before them; counted pre-approval (a rejected edit
	// only loses a dedupe opportunity, never blocks real work).
	if call.Name == "edit" || call.Name == "write" {
		if reason := w.appBuilderMetaWriteRefusal(call); reason != "" {
			return false, reason, nil
		}
		w.mutationSeq++
	}
	if reason := w.duplicateBgRefusal(call); reason != "" {
		return false, reason, nil
	}
	ch := make(chan approvalOutcome, 1)
	id := call.ID
	if id == "" {
		id = randomID8()
	}
	var mcpBinding *mcpToolBinding
	if b, ok := w.lookupEagerBinding(call.Name); ok {
		cp := b
		mcpBinding = &cp
	}
	select {
	case w.env.inbox <- w.stamp(workerApprovalReqMsg{gen: w.snap.gen, id: id, tool: call.Name, args: call.Arguments, callID: call.ID, mcpBinding: mcpBinding, reply: ch}):
	case <-w.ctx.Done():
		return false, "Turn cancelled", nil
	}
	select {
	case out := <-ch:
		trace("worker.approve.resolved", map[string]any{"sid": w.env.actorID, "tool": call.Name, "approved": out.approved, "stale": out.stale})
		if out.stale || w.ctx.Err() != nil {
			return false, "Turn cancelled", nil
		}
		if out.hasPolicySync {
			w.syncLiveAccessFromOutcome(out)
		} else if w.sandbox != nil && len(out.effectiveRules) > 0 {
			w.sandbox.UpdateRules(out.effectiveRules)
		}
		if !out.approved {
			if out.reason != "" {
				return false, out.reason, nil
			}
			if out.decision == "deny" && out.meta != nil {
				capLabel := out.meta.Capability
				if capLabel == "" {
					capLabel = "tool"
				}
				targetLabel := out.meta.Target
				if targetLabel == "" {
					targetLabel = call.Name
				}
				return false, fmt.Sprintf("Permission denied by user for %s: %s. Do not retry this blocked action; use an alternative inside the workspace or ask the user.", capLabel, targetLabel), nil
			}
			return false, "User rejected tool execution", nil
		}
		execArgs := canonArgs
		if w.env.secrets != nil && !isSecretSubstitutionExemptTool(call.Name) {
			snap := w.env.secrets.snapshot()
			if snap != nil && snap.configured && snap.locked {
				if lockedNames := extractAnySecretPlaceholders(string(canonArgs)); len(lockedNames) > 0 {
					unlocked, cancelReason := w.waitForVaultUnlock(call.Name, lockedNames)
					if !unlocked {
						return false, cancelReason, nil
					}
					snap = w.env.secrets.snapshot()
				}
			}
			w.syncSecretRedactors()
			if snap != nil && len(snap.entries) > 0 {
				subArgs, matched, subErr := substituteSecretsInJSON(canonArgs, snap)
				if subErr != nil {
					return false, fmt.Sprintf("invalid tool arguments: %v", subErr), nil
				}
				if len(matched) > 0 {
					var askPlaceholders []string
					for _, sec := range matched {
						if sec.Ask {
							askPlaceholders = append(askPlaceholders, formatSecretPlaceholder(sec.Name))
						}
					}
					if len(askPlaceholders) > 0 {
						allowed, denyReason := w.askSecretApproval(id, call.Name, canonArgs, mcpBinding, askPlaceholders)
						if !allowed {
							return false, denyReason, nil
						}
					}
					w.pinSubstitutedSecrets(matched)
					w.syncSecretRedactors()
					execArgs = subArgs
				}
			}
		} else {
			w.syncSecretRedactors()
		}
		w.setActiveApprovalTool(id, call.Name, canonArgs, out.callGrants)
		return true, "", execArgs
	case <-w.ctx.Done():
		return false, "Turn cancelled", nil
	}
}

func (w *turnBridge) pinSubstitutedSecrets(entries []SecretEntry) {
	if len(entries) == 0 {
		return
	}
	w.pinnedSecretsMu.Lock()
	for _, e := range entries {
		if e.Value == "" {
			continue
		}
		dup := false
		for _, cur := range w.pinnedSecrets {
			if cur.Name == e.Name && cur.Value == e.Value {
				dup = true
				break
			}
		}
		if !dup {
			w.pinnedSecrets = append(w.pinnedSecrets, SecretEntry{Name: e.Name, Value: e.Value, Ask: e.Ask})
		}
	}
	w.pinnedSecretsMu.Unlock()
}

func (w *turnBridge) snapshotPinnedSecrets() []SecretEntry {
	w.pinnedSecretsMu.RLock()
	if len(w.pinnedSecrets) == 0 {
		w.pinnedSecretsMu.RUnlock()
		return nil
	}
	out := make([]SecretEntry, len(w.pinnedSecrets))
	copy(out, w.pinnedSecrets)
	w.pinnedSecretsMu.RUnlock()
	return out
}

func (w *turnBridge) hasPinnedSecrets() bool {
	w.pinnedSecretsMu.RLock()
	has := len(w.pinnedSecrets) > 0
	w.pinnedSecretsMu.RUnlock()
	return has
}

func (w *turnBridge) clearPinnedSecrets() {
	if w == nil {
		return
	}
	w.pinnedSecretsMu.Lock()
	clear(w.pinnedSecrets)
	w.pinnedSecrets = nil
	w.pinnedSecretsMu.Unlock()
}

func (w *turnBridge) syncSecretRedactors() {
	var rt func(string) string
	var rr func(core.ToolResult) core.ToolResult
	if (w.env.secrets != nil && w.env.secrets.Count() > 0) || w.hasPinnedSecrets() {
		rt = w.redactSecretString
		rr = w.redactToolResult
	}
	if w.agent != nil {
		w.agent.SetRedactors(rt, rr)
	}
}

func (w *turnBridge) redactSecretString(s string) string {
	if s == "" {
		return s
	}
	pinned := w.snapshotPinnedSecrets()
	if w.env.secrets == nil && len(pinned) == 0 {
		return s
	}
	return w.env.secrets.RedactTextWithPinned(s, pinned)
}

func (w *turnBridge) redactToolResult(res core.ToolResult) core.ToolResult {
	pinned := w.snapshotPinnedSecrets()
	if w.env.secrets == nil && len(pinned) == 0 {
		return res
	}
	return w.env.secrets.RedactToolResultWithPinned(res, pinned)
}

func (w *turnBridge) cancelTurnForVaultLocked() {
	w.vaultCancelled.Store(true)
	w.fatalMu.Lock()
	cancel := w.turnCancel
	w.fatalMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (w *turnBridge) waitForVaultUnlock(toolName string, secretNames []string) (bool, string) {
	if w.ctx.Err() != nil {
		return false, "Turn cancelled"
	}
	unlockReqID, ch, cleanup := w.env.secrets.RegisterUnlockWaiter(w.env.actorID, toolName, secretNames)
	defer cleanup()
	if unlockReqID == "" {
		// Vault was already unlocked concurrently before registration.
		return true, ""
	}
	const unlockWaitWindow = 15 * time.Minute
	w.declareWait("secrets_unlock", time.Now().Add(unlockWaitWindow))
	defer w.declareWait("", time.Time{})

	w.emit(map[string]any{
		"type":        "secrets_unlock_required",
		"hostId":      w.cfg.HostID,
		"sessionId":   w.env.actorID,
		"requestId":   unlockReqID,
		"reason":      "tool",
		"toolName":    toolName,
		"secretNames": secretNames,
	})

	hbTick := time.NewTicker(15 * time.Second)
	defer hbTick.Stop()
	for {
		select {
		case outcome := <-ch:
			if outcome == "unlocked" {
				return true, ""
			}
			w.cancelTurnForVaultLocked()
			return false, "Secrets vault remained locked; cancelled by user"
		case <-hbTick.C:
			w.heartbeat()
			w.declareWait("secrets_unlock", time.Now().Add(unlockWaitWindow))
		case <-w.ctx.Done():
			w.emit(map[string]any{
				"type":      "secrets_unlock_resolved",
				"hostId":    w.cfg.HostID,
				"sessionId": w.env.actorID,
				"requestId": unlockReqID,
				"outcome":   "cancelled",
			})
			return false, "Turn cancelled"
		}
	}
}

func (w *turnBridge) askSecretApproval(baseCallID, toolName string, origArgs json.RawMessage, mcpBinding *mcpToolBinding, askPlaceholders []string) (bool, string) {
	if w.ctx.Err() != nil {
		return false, "Turn cancelled"
	}
	if w.env.inbox == nil {
		return false, "Secret usage denied by user"
	}
	target := strings.Join(askPlaceholders, ", ")
	noun := "secret"
	if len(askPlaceholders) > 1 {
		noun = "secrets"
	}
	reason := fmt.Sprintf("Tool %q requested %s %s (ask mode enabled)", toolName, noun, target)
	secretCallID := baseCallID + "__secret"
	meta := &tools.ToolApprovalMeta{
		Capability:      "secret",
		Target:          target,
		Reason:          reason,
		Risk:            "high",
		AccessMode:      w.liveAccessMode(),
		CanAllowSession: false,
		CanAllowAlways:  false,
	}
	ch := make(chan approvalOutcome, 1)
	select {
	case w.env.inbox <- w.stamp(workerApprovalReqMsg{
		gen:          w.snap.gen,
		id:           secretCallID,
		callID:       secretCallID,
		tool:         toolName,
		args:         origArgs,
		meta:         meta,
		mcpBinding:   mcpBinding,
		secretPrompt: true,
		reply:        ch,
	}):
	case <-w.ctx.Done():
		return false, "Turn cancelled"
	}
	select {
	case out := <-ch:
		if out.stale || w.ctx.Err() != nil {
			return false, "Turn cancelled"
		}
		if out.hasPolicySync {
			w.syncLiveAccessFromOutcome(out)
		} else if w.sandbox != nil && len(out.effectiveRules) > 0 {
			w.sandbox.UpdateRules(out.effectiveRules)
		}
		if !out.approved {
			if out.reason != "" {
				return false, out.reason
			}
			return false, "Secret usage denied by user"
		}
		return true, ""
	case <-w.ctx.Done():
		return false, "Turn cancelled"
	}
}

func isPlanModeSnapshot(snap workerSnapshot) bool {
	type modeSkill struct {
		name     string
		priority int
	}
	var activeModes []modeSkill
	for name, s := range snap.skills {
		if s.Active && (name == "plan" || name == "learning" || name == "build" || name == "swarm") {
			activeModes = append(activeModes, modeSkill{name: name, priority: s.Priority})
		}
	}
	if len(activeModes) > 0 {
		sort.Slice(activeModes, func(i, j int) bool {
			if activeModes[i].priority != activeModes[j].priority {
				return activeModes[i].priority < activeModes[j].priority
			}
			return activeModes[i].name < activeModes[j].name
		})
		return activeModes[0].name == "plan"
	}
	return false
}

func (w *turnBridge) isExecScriptReadOnly() bool {
	return w.snap.forceReadOnly || isPlanModeSnapshot(w.snap)
}

func resolveSessionPathForTracker(cwd, p string) string {
	p = tools.NormalizePlatformPath(strings.TrimSpace(p))
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	if cwd == "" {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(cwd, p))
}

func seedFileTrackerFromSession(ft *tools.FileTracker, cwd string, snap workerSnapshot) {
	if ft == nil {
		return
	}
	ft.Seed(snap.knownReadFiles, snap.knownWrittenFiles)
	errCalls := make(map[string]bool)
	for _, m := range snap.messages {
		for _, c := range m.Content {
			if tr, ok := c.(provider.ToolResultBlock); ok && tr.IsError && tr.CallID != "" {
				errCalls[tr.CallID] = true
			}
		}
	}
	for _, m := range snap.messages {
		for _, c := range m.Content {
			tc, ok := c.(provider.ToolCallBlock)
			if !ok || tc.Server || (tc.ID != "" && errCalls[tc.ID]) {
				continue
			}
			if tc.Name != "read" && tc.Name != "write" && tc.Name != "edit" {
				continue
			}
			var a struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(tc.Arguments, &a); err != nil || strings.TrimSpace(a.Path) == "" {
				continue
			}
			abs := resolveSessionPathForTracker(cwd, a.Path)
			if abs == "" {
				continue
			}
			if tc.Name == "read" {
				ft.MarkRead(abs)
			} else {
				ft.MarkWritten(abs)
			}
		}
	}
	if snap.compaction != nil {
		for _, p := range snap.compaction.ReadFiles {
			if abs := resolveSessionPathForTracker(cwd, p); abs != "" {
				ft.MarkRead(abs)
			}
		}
		for _, p := range snap.compaction.ModifiedFiles {
			if abs := resolveSessionPathForTracker(cwd, p); abs != "" {
				ft.MarkWritten(abs)
			}
		}
		for _, b := range snap.compaction.ActiveBlocks() {
			for _, p := range b.ReadFiles {
				if abs := resolveSessionPathForTracker(cwd, p); abs != "" {
					ft.MarkRead(abs)
				}
			}
			for _, p := range b.ModifiedFiles {
				if abs := resolveSessionPathForTracker(cwd, p); abs != "" {
					ft.MarkWritten(abs)
				}
			}
		}
	}
	for _, tf := range snap.incoming {
		if abs := resolveSessionPathForTracker(cwd, tf.Path); abs != "" {
			ft.MarkRead(abs)
		}
	}
	ft.SeedReadLedger(snap.readLedger)
}

func (w *turnBridge) matchPathRulesForAbsPath(absPath string) string {
	if w == nil || w.pathRuleMatcher == nil || strings.TrimSpace(w.sessionCWD) == "" || strings.TrimSpace(absPath) == "" {
		return ""
	}
	if canonicalSessionMode(w.snap.options.Mode) != "agentic" {
		return ""
	}
	wsRoot := filepath.Clean(w.sessionCWD)
	if canon, err := filepath.EvalSymlinks(wsRoot); err == nil && canon != "" {
		wsRoot = filepath.Clean(canon)
	}
	target := filepath.Clean(absPath)
	if canon, err := filepath.EvalSymlinks(target); err == nil && canon != "" {
		target = filepath.Clean(canon)
	}
	rel, err := filepath.Rel(wsRoot, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return ""
	}
	matched := w.pathRuleMatcher.MatchNewPathRules(filepath.ToSlash(rel))
	if len(matched) == 0 {
		return ""
	}
	parts := make([]string, 0, len(matched))
	for _, r := range matched {
		if formatted := strings.TrimSpace(rules.FormatPathRule(r)); formatted != "" {
			parts = append(parts, formatted)
		}
	}
	return strings.Join(parts, "\n")
}

func (w *turnBridge) checkPTCReadPolicy(ctx context.Context, toolName string, args json.RawMessage) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	ok, reason := w.checkExploreSubTool(toolName, args)
	if !ok {
		if reason == "" {
			reason = fmt.Sprintf("tool %q is not permitted in read-only script sandbox", toolName)
		}
		return fmt.Errorf("%s", reason)
	}
	return nil
}

func (w *turnBridge) onPTCToolCalled(_ context.Context, _ string, _ json.RawMessage, _ core.ToolResult, _ error) {
	w.heartbeat()
}

// checkExploreSubTool enforces the parent session's active skill policy
// (tool/argument denials) and permission policy/access mode on every sub-tool
// call executed by ExploreTool. Designed to wire directly into
// ExploreTool.BeforeSubTool.
func (w *turnBridge) checkExploreSubTool(tool string, args json.RawMessage) (bool, string) {
	if skills.IsMCPTool(tool) {
		return false, fmt.Sprintf("MCP tool %q is not available in explore subagent", tool)
	}
	canonArgs, err := canonicalizeToolArgsForTool(tool, args)
	if err != nil {
		return false, fmt.Sprintf("explore sub-tool %q arguments rejected: %v", tool, err)
	}
	w.skillMu.Lock()
	eff := w.skillEff
	w.skillMu.Unlock()
	if eff.ToolDecision(tool) == skills.PolicyDeny {
		return false, fmt.Sprintf("tool %q is denied by the active skill policy", tool)
	}
	if reason := skillsArgRestriction(eff, tool, canonArgs); reason != "" {
		return false, reason
	}
	sp := skillsApproval(eff, tool, canonArgs)
	if sp == skills.PolicyDeny {
		return false, fmt.Sprintf("tool %q is denied by the active skill policy", tool)
	}

	rules := w.effectivePermissionRules()
	if w.sandbox != nil {
		if liveRules, ok := w.sandbox.LiveRules(); ok {
			rules = liveRules
		} else if effRules := w.sandbox.EffectiveRules(); len(effRules) > 0 {
			rules = effRules
		}
	}
	if tool == "session_history" {
		if effRule, r := tools.MatchRules(rules, "tool", "session_history", w.sessionCWD); effRule == "deny" {
			return false, fmt.Sprintf("Blocked by permission rule %q", r.Pattern)
		}
		return true, ""
	}

	effAccess := w.liveAccessMode()
	evalAccess := effAccess
	if sp == skills.PolicyYolo && !eff.AskAutoApprove && evalAccess == "ask" {
		evalAccess = "auto"
	}
	sensitiveReadPol, shellPipePol := w.liveGuardPolicies()
	policyOpts := tools.ToolPolicyOptions{
		SensitiveDaemonReadPolicy:    sensitiveReadPol,
		ShellPipeToInterpreterPolicy: shellPipePol,
	}
	if w.sandbox != nil {
		if w.sandbox.IsHarnessAssistant() {
			if blocked := harnessHardBlockedToolPath(tool, canonArgs, w.sessionCWD); blocked != "" {
				return false, fmt.Sprintf("Protected daemon secret path: accessing %q is not allowed", blocked)
			}
		}
		policyOpts.ExtraReadOnlyRoots = w.sandbox.ReadOnlyExtraRoots()
		policyOpts.ExtraScratchRoots = w.sandbox.ScratchRoots()
		policyOpts.BlockedLoopbackPorts = w.sandbox.BlockedLoopbackPortsCopy()
		policyOpts.HarnessAssistant = w.sandbox.IsHarnessAssistant()
		policyOpts.AllowedCLIExe = w.sandbox.AllowedCLIExeCopy()
	}
	eval := tools.EvaluateToolCallWithOptions(tool, canonArgs, evalAccess, w.sessionCWD, w.brainDir, true, rules, policyOpts)
	switch eval.Verdict {
	case tools.VerdictAllow:
		return true, ""
	case tools.VerdictDeny:
		reason := eval.Meta.Reason
		if reason == "" {
			reason = fmt.Sprintf("Blocked by permission policy for %s: %s", eval.Meta.Capability, eval.Meta.Target)
		}
		return false, reason
	default:
		reason := eval.Meta.Reason
		if reason == "" {
			reason = fmt.Sprintf("Permission required for %s (%s) in explore subagent", tool, eval.Meta.Target)
		}
		return false, reason
	}
}

type approvalOutcome struct {
	reason                       string
	approved                     bool
	stale                        bool
	decision                     string
	meta                         *tools.ToolApprovalMeta
	grantedRule                  *tools.PermissionRule
	callGrants                   []tools.PermissionRule
	effectiveRules               []tools.PermissionRule
	hasPolicySync                bool
	accessMode                   string
	sensitiveDaemonReadPolicy    string
	shellPipeToInterpreterPolicy string
}

func (w *turnBridge) askQuestions(ctx context.Context, req tools.QuestionRequest) ([][]string, error) {
	trace("worker.question.enter", map[string]any{"sid": w.env.actorID, "n": len(req.Questions), "gen": w.snap.gen})
	ch := make(chan questionOutcome, 1)
	id := randomID8()
	select {
	case w.env.inbox <- w.stamp(workerQuestionReqMsg{gen: w.snap.gen, id: id, req: req, reply: ch}):
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-w.ctx.Done():
		return nil, w.ctx.Err()
	}
	select {
	case out := <-ch:
		trace("worker.question.resolved", map[string]any{"sid": w.env.actorID, "stale": out.stale, "nAnswers": len(out.answers)})
		if out.stale || w.ctx.Err() != nil {
			return nil, context.Canceled
		}
		return out.answers, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-w.ctx.Done():
		return nil, w.ctx.Err()
	}
}

type questionOutcome struct {
	answers [][]string
	stale   bool
}

func (w *turnBridge) requestConvert(ctx context.Context, filename string, b64data string) (string, error) {
	trace("worker.convert.enter", map[string]any{"sid": w.env.actorID, "file": filename, "bytes": len(b64data)})
	// Browser-assisted conversion (v1 convert.go semantics): emit
	// convert_request, wait for convert_response (60s), stale gen aborts.
	// No browser (or timeout) falls back to the binary error — never hangs.
	id := fmt.Sprintf("%x", randomConvertID())
	reply := make(chan any, 1)
	select {
	case w.env.inbox <- w.stamp(workerConvertReqMsg{gen: w.snap.gen, id: id, filename: filename, data: b64data, reply: reply}):
	case <-ctx.Done():
		return "", ctx.Err()
	case <-w.ctx.Done():
		return "", w.ctx.Err()
	}
	select {
	case r := <-reply:
		out, _ := r.(convertOutcome)
		if out.stale || w.ctx.Err() != nil {
			return "", context.Canceled
		}
		if out.err != "" {
			return "", fmt.Errorf("%s", out.err)
		}
		return out.text, nil
	case <-time.After(convertTimeout):
		return "", fmt.Errorf("no browser available for conversion")
	case <-ctx.Done():
		return "", ctx.Err()
	case <-w.ctx.Done():
		return "", w.ctx.Err()
	}
}

func (w *turnBridge) updateTodos(items []tools.TodoItem) error {
	if w.ctx.Err() != nil {
		return context.Canceled
	}
	cp := append([]tools.TodoItem{}, items...)
	w.todos = cp
	w.sendInbox(walAppendMsg{ev: walEvent{Type: walTypeTodos, Todos: cp}})
	w.emit(map[string]any{"type": "agent_event", "hostId": w.cfg.HostID, "sessionId": w.env.actorID, "event": map[string]any{"type": "todo_update", "items": items}})
	return nil
}

// listRunningBgTasks asks the session actor for the session's
// running background tasks (it owns BgTasks). Any failure reads as
// "none known": live-state reminders degrade to omitting the
// section instead of stalling the turn.
func (w *turnBridge) listRunningBgTasks() []BgTask {
	if w.env.inbox == nil {
		return nil
	}
	reply := make(chan any, 1)
	select {
	case w.env.inbox <- w.stamp(bgTaskListMsg{Reply: reply}):
	case <-w.ctx.Done():
		return nil
	}
	select {
	case r := <-reply:
		res, _ := r.(bgTaskListResult)
		return res.Tasks
	case <-w.ctx.Done():
		return nil
	case <-time.After(replyTimeout):
		return nil
	}
}

// stateSectionsText renders the live session state (running
// background tasks above the active todo list) for checkpoint notices.
// Empty when neither section has content.
func (w *turnBridge) stateSectionsText() string {
	return strings.Join(turnStateSections(w.listRunningBgTasks(), w.todos, time.Now()), "\n")
}

// modelSwitchExtraText renders live runtime state for <model_switch> handoff
// notices: running background tasks + open todos, active Goal Mode objective
// and remaining time (root sessions only), and active Swarm worker rollup.
func (w *turnBridge) modelSwitchExtraText() string {
	var parts []string
	if state := strings.TrimSpace(w.stateSectionsText()); state != "" {
		parts = append(parts, state)
	}
	if !isChildSessionKind(w.snap.sessionKind) && w.snap.goalActive && w.env.inbox != nil && w.ctx != nil {
		if gResp, err := w.HandleGoalTool(w.ctx, tools.GoalToolRequest{Op: "get"}); err == nil && gResp.Details != nil {
			if obj, _ := gResp.Details["objective"].(string); strings.TrimSpace(obj) != "" {
				line := "Active Goal Mode: " + strings.TrimSpace(obj)
				if rem, _ := gResp.Details["remaining"].(string); strings.TrimSpace(rem) != "" {
					line += " (time remaining: " + strings.TrimSpace(rem) + ")"
				}
				parts = append(parts, line)
			}
		}
	}
	if w.env.swarms != nil {
		if r := w.env.swarms.RollupForCoordinator(w.env.actorID); r != nil && r.Active {
			var sb strings.Builder
			fmt.Fprintf(&sb, "Active Swarm: %d/%d worker(s) working", r.Working, r.Total)
			if r.NeedsYou > 0 {
				fmt.Fprintf(&sb, ", %d waiting for approval", r.NeedsYou)
			}
			if r.Stalled {
				sb.WriteString(" (stalled)")
			}
			parts = append(parts, sb.String())
		}
	}
	return strings.Join(parts, "\n")
}

// finishBlockWarning implements the finish tool's incomplete check:
// open todo items block finishing, and the warning also lists any
// background tasks still running. The todo cache is current as of
// the latest todo tool call on this worker.
func (w *turnBridge) finishBlockWarning() string {
	// Never block the mandatory Goal deadline wrap-up report on open todos.
	if w.snap.goalWrapUp {
		return ""
	}
	// Never block parking or progress updates while Swarm workers or subagents are actively running.
	if w.env.swarms != nil {
		if r := w.env.swarms.RollupForCoordinator(w.env.actorID); r != nil && r.Active && r.Working > 0 {
			return ""
		}
	}
	if w.env.subagents != nil {
		if r := w.env.subagents.RollupForParent(w.env.actorID); r != nil && r.Running > 0 {
			return ""
		}
	}
	if open, _ := openTodos(w.todos); len(open) == 0 {
		return ""
	}
	return finishBlockedWarning(w.listRunningBgTasks(), w.todos, time.Now())
}

// HandleGoalTool implements tools.GoalHost by routing root-agent `goal` tool
// requests through the owning sessionActor mailbox (single-writer invariant).
func (w *turnBridge) HandleGoalTool(ctx context.Context, req tools.GoalToolRequest) (tools.GoalToolResponse, error) {
	if isChildSessionKind(w.snap.sessionKind) {
		return tools.GoalToolResponse{}, fmt.Errorf("goal tool is only available to the root session agent")
	}
	if w.env.inbox == nil {
		return tools.GoalToolResponse{}, fmt.Errorf("goal host unavailable")
	}
	reply := make(chan any, 1)
	select {
	case w.env.inbox <- w.stamp(goalToolReqMsg{gen: w.snap.gen, req: req, Reply: reply}):
	case <-ctx.Done():
		return tools.GoalToolResponse{}, ctx.Err()
	case <-w.ctx.Done():
		return tools.GoalToolResponse{}, context.Canceled
	}
	select {
	case r := <-reply:
		res, ok := r.(goalToolRes)
		if !ok {
			return tools.GoalToolResponse{}, fmt.Errorf("invalid goal response")
		}
		if res.err != "" {
			return res.resp, fmt.Errorf("%s", res.err)
		}
		return res.resp, nil
	case <-ctx.Done():
		return tools.GoalToolResponse{}, ctx.Err()
	case <-w.ctx.Done():
		return tools.GoalToolResponse{}, context.Canceled
	case <-time.After(replyTimeout):
		return tools.GoalToolResponse{}, fmt.Errorf("goal tool timed out")
	}
}

func (w *turnBridge) requestGoalPostCompactionReanchor(compactionRev int) string {
	if compactionRev <= 0 || w.env.inbox == nil || isChildSessionKind(w.snap.sessionKind) {
		return ""
	}
	reply := make(chan any, 1)
	select {
	case w.env.inbox <- w.stamp(goalCompactionReanchorMsg{gen: w.snap.gen, CompactionRev: compactionRev, Reply: reply}):
	case <-w.ctx.Done():
		return ""
	case <-time.After(replyTimeout):
		return ""
	}
	select {
	case r := <-reply:
		res, _ := r.(goalCompactionReanchorResult)
		return res.Reminder
	case <-w.ctx.Done():
		return ""
	case <-time.After(replyTimeout):
		return ""
	}
}

// BgAwaitHost: wake an bg_await early when any session job finishes (push
// from the bg supervisor).
func (w *turnBridge) WaitForAnyJob(sessionID string, done <-chan struct{}) <-chan struct{} {
	if w.env.bg == nil {
		return nil
	}
	return w.env.bg.subscribeFinish(sessionID, done)
}

// BgTaskStatus implements tools.BgAwaitCheckHost: the session actor owns
// the BgTasks, so this asks it (fast mailbox round-trip). Unknown ids
// report ok=false — bg_await warns, never fails.
func (w *turnBridge) BgTaskStatus(sessionID, jobID string) (string, string, bool) {
	if sessionID != "" && sessionID != w.env.actorID {
		return "", "", false
	}
	reply := make(chan any, 1)
	select {
	case w.env.inbox <- w.stamp(bgTaskReadMsg{JobID: jobID, Offset: 1, Limit: 1, Reply: reply}):
	case <-w.ctx.Done():
		return "", "", false
	}
	select {
	case r := <-reply:
		res, _ := r.(bgTaskReadResult)
		if !res.Found || res.Error != "" {
			return "", "", false
		}
		return res.Status, res.Label, true
	case <-w.ctx.Done():
		return "", "", false
	case <-time.After(replyTimeout):
		return "", "", false
	}
}

// BgCancelHost.
func (w *turnBridge) CancelBackgroundJob(callerSessionID, jobID string) (tools.BgCancelOutcome, error) {
	if w.env.bg == nil {
		return tools.BgCancelOutcome{}, fmt.Errorf("no background support")
	}
	return w.env.bg.cancelJob(callerSessionID, jobID)
}

// BgCheckHost: the session actor owns the logs.
func (w *turnBridge) ReadBackgroundTask(callerSessionID, jobID string, offset, limit int) (tools.BgCheckResult, error) {
	reply := make(chan any, 1)
	if callerSessionID != "" && callerSessionID != w.env.actorID {
		return tools.BgCheckResult{}, fmt.Errorf("bg_check: foreign task")
	}
	select {
	case w.env.inbox <- w.stamp(bgTaskReadMsg{JobID: jobID, Offset: offset, Limit: limit, Reply: reply}):
	case <-w.ctx.Done():
		return tools.BgCheckResult{}, fmt.Errorf("bg_check: session busy")
	}
	select {
	case r := <-reply:
		res, _ := r.(bgTaskReadResult)
		if res.Error != "" {
			return tools.BgCheckResult{}, fmt.Errorf("%s", res.Error)
		}
		return tools.BgCheckResult{Found: res.Found, Kind: res.Kind, Label: res.Label, Command: res.Command, Status: res.Status, ExitCode: res.ExitCode, Text: res.Text, From: res.From, To: res.To, Total: res.Total, Dropped: res.Dropped, Truncated: res.Truncated}, nil
	case <-w.ctx.Done():
		return tools.BgCheckResult{}, fmt.Errorf("bg_check: session busy")
	case <-time.After(replyTimeout):
		return tools.BgCheckResult{}, fmt.Errorf("bg_check: session busy")
	}
}

// slowHook registers a bg job on the supervisor and returns the
// (id, logPath, stream, finish) tuple. The child owns its log output;
// stream emits live bg_output and finish uses the supervisor lifetime.
func (w *turnBridge) slowHook() tools.SlowHook {
	return func(kind, cmd string, process tools.BackgroundProcess) (string, string, func(string), func(string, bool, int)) {
		if w.env.bg == nil {
			// No supervisor (tests): local stub that still detaches.
			id := "bg_" + randomID8()
			finish := func(result string, isError bool, exitCode int) {
				_ = result
				_ = isError
			}
			return id, "", func(string) {}, finish
		}
		safeCmd := w.redactSecretString(cmd)
		displayLabel := w.redactSecretString(strings.TrimSpace(process.Label))
		if displayLabel == "" {
			displayLabel = safeCmd
		}
		logPath := process.LogPath
		reply := make(chan any, 1)
		select {
		case w.env.bg.inbox <- Envelope{Payload: bgRegisterMsg{Kind: kind, SessionID: w.env.actorID, Label: displayLabel, Command: safeCmd, LogPath: logPath, BrainLog: process.BrainLog, StderrPath: process.StderrPath, NoDedupe: process.NoDedupe, PID: process.PID, JobID: process.JobID, StartedAt: process.StartedAt, Stop: process.Stop, Reply: reply}}:
		case <-w.ctx.Done():
			if process.Stop != nil {
				process.Stop()
			}
			return "", "", func(string) {}, func(string, bool, int) {}
		}
		var reg bgRegisterResult
		select {
		case r := <-reply:
			reg, _ = r.(bgRegisterResult)
		case <-w.ctx.Done():
			if process.Stop != nil {
				process.Stop()
			}
			return "", "", func(string) {}, func(string, bool, int) {}
		case <-time.After(replyTimeout):
			if process.Stop != nil {
				process.Stop()
			}
			return "", "", func(string) {}, func(string, bool, int) {}
		}
		if reg.Error != "" || reg.JobID == "" {
			if process.Stop != nil {
				process.Stop()
			}
			return "", "", func(string) {}, func(string, bool, int) {}
		}
		id := reg.JobID
		if w.jobMutationMark == nil {
			w.jobMutationMark = map[string]int{}
		}
		w.jobMutationMark[id] = w.mutationSeq
		// Register the session-global BgTask: from here every chunk is
		// durable in session+WAL, independent of turn state.
		//
		// Display delivery uses a job-scoped context, so mailbox pressure
		// and turn completion cannot silently drop updates. Full output also
		// remains in the runner log for recovery and later inspection.
		jobCtx, jobStop := context.WithCancel(context.Background())
		send := func(payload any) { w.sendBgTask(jobCtx, payload) }
		startedAt := process.StartedAt
		if startedAt <= 0 {
			startedAt = time.Now().UnixMilli() - 10000
		}
		send(bgTaskRegisterMsg{JobID: id, Kind: kind, Label: displayLabel, Command: safeCmd, StartedAt: startedAt})
		stream := func(chunk string) {
			if chunk == "" {
				return
			}
			// Session-first: the chunk lands in the BgTask (RAM + WAL);
			// the actor emits the numbered bg_output for the live card.
			send(bgTaskChunkMsg{JobID: id, Text: w.redactSecretString(chunk)})
		}
		var once sync.Once
		finish := func(result string, isError bool, exitCode int) {
			once.Do(func() {
				status := BgStatusDone
				if isError {
					status = BgStatusError
				}
				// Terminal BgTask first (trim + persist + cleanup), then
				// the supervisor finish (notice/wake-up). Late chunks
				// (pump tail) still deliver: jobStop runs AFTER the
				// terminal message lands.
				send(bgTaskFinishMsg{JobID: id, Status: status, ExitCode: exitCode})
				jobStop()
				select {
				case w.env.bg.inbox <- Envelope{Payload: bgFinishMsg{JobID: id, Status: status, Result: w.redactSecretString(result), ExitCode: exitCode}}:
				case <-w.env.bg.done:
				}
			})
		}
		fullLog := process.BrainLog
		if fullLog == "" {
			fullLog = logPath
		}
		return id, fullLog, stream, finish
	}
}

// sendBgTask delivers a bg chunk/terminal RELIABLY: it retries under
// mailbox pressure and outlives the turn (jobCtx, not w.ctx). A chunk is
// needed by the live display, so delivery applies backpressure: the
// send blocks (backpressure on the pump) and only gives up when the job
// itself ends or delivery stalls for 60s — and then it says so.
func (w *turnBridge) sendBgTask(jobCtx context.Context, payload any) {
	if w.env.inbox == nil {
		return
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		select {
		case w.env.inbox <- w.stamp(payload):
			return
		case <-jobCtx.Done():
			// Job finished: one last blocking attempt (drain window),
			// then stop — terminal already landed in order.
			select {
			case w.env.inbox <- w.stamp(payload):
			case <-time.After(time.Second):
				trace("bg.chunk.lost", map[string]any{"sid": w.env.actorID, "reason": "job ended"})
			}
			return
		case <-time.After(50 * time.Millisecond):
			if time.Now().After(deadline) {
				trace("bg.chunk.lost", map[string]any{"sid": w.env.actorID, "reason": "delivery stalled"})
				return
			}
		}
	}
}

// ---- message persistence hooks ----

func (w *turnBridge) onMessageAppended(m provider.Message) {
	if m.TurnIndex == 0 {
		m.TurnIndex = w.snap.turnIndex
	}
	w.sendInbox(walAppendMsg{ev: walMsgEvent(m), liveReset: m.Role == provider.RoleAssistant})
	if m.Role == provider.RoleAssistant {
		if model := strings.TrimSpace(m.Meta["model"]); model != "" && model != w.lastPersistedModel {
			w.lastPersistedModel = model
			w.sendInbox(walAppendMsg{ev: walEvent{Type: walTypeMeta, LastModel: model, noTouchUpdatedAt: true}})
		}
	}
}

func (w *turnBridge) onCacheMissAnomaly(ev core.CacheMissAnomaly) {
	trace("cache_miss_anomaly", map[string]any{
		"sessionId":       w.env.actorID,
		"step":            ev.Step,
		"expectedMin":     ev.ExpectedMin,
		"actualCacheRead": ev.ActualCacheRead,
		"cacheWrite":      ev.CacheWrite,
		"inputTokens":     ev.InputTokens,
		"elapsedMs":       ev.ElapsedMs,
	})
	fmt.Printf("[WARN] cache_miss_anomaly session=%s step=%d expectedMin=%d actualCacheRead=%d cacheWrite=%d inputTokens=%d elapsedMs=%d\n",
		w.env.actorID, ev.Step, ev.ExpectedMin, ev.ActualCacheRead, ev.CacheWrite, ev.InputTokens, ev.ElapsedMs)
}

func (w *turnBridge) onCompactionState(state *core.CompactionState) {
	if state == nil {
		return
	}
	cp := state.Clone()
	sig := foldSigOf(cp)
	foldChanged := sig != w.lastFoldSig || w.snap.compact
	w.lastFoldSig = sig
	usage := w.agent.Cost()
	var ctxCopy *SessionContext
	func() {
		defer func() { _ = recover() }()
		if w.agent != nil {
			ctxCopy = estimateContext(w.agent, w.modelInfo)
		}
	}()
	w.sendInbox(walAppendMsg{ev: walEvent{Type: walTypeCompaction, Compaction: cp, Usage: &usage, Context: ctxCopy}})
	if foldChanged {
		w.emit(tailContentEvent(w.cfg.HostID, w.env.actorID, "session_compacted", w.compactionView(cp, usage, ctxCopy), 0, map[string]any{
			"context": ctxCopy, "usage": usage, "auto": !w.snap.compact,
		}))
	}
}

func (w *turnBridge) compactionView(state *core.CompactionState, usage provider.Usage, ctxCopy *SessionContext) *SessionRecord {
	hist := w.agent.History()
	baseIdx := w.agent.BaseMsgIdx()
	return &SessionRecord{
		ID: w.env.actorID, Model: w.modelToUse, Options: w.snap.options, Status: "running",
		Messages: hist, Compaction: state, Usage: usage, Context: ctxCopy, Attachments: w.snap.attachments,
		HotBaseTurn: w.snap.hotBaseTurn, HotBaseMsgIdx: baseIdx,
		TotalTurns: max(w.snap.totalTurns, w.snap.turnIndex), TotalMsgs: baseIdx + len(hist),
		SessionKind:     w.snap.sessionKind,
		AppID:           w.snap.appID,
		ParentSessionID: w.snap.parentSessionID,
		RootSessionID:   w.snap.rootSessionID,
		SwarmID:         w.snap.swarmID,
	}
}

func (w *turnBridge) recordEvUsage(cumulative provider.Usage) {
	w.usageMu.Lock()
	w.lastEvUsage = cumulative
	w.hasEvUsage = true
	w.usageMu.Unlock()
}

func (w *turnBridge) consumeEvUsage(cumulative provider.Usage) bool {
	w.usageMu.Lock()
	dup := w.hasEvUsage && w.lastEvUsage == cumulative
	if dup {
		w.hasEvUsage = false
	}
	w.usageMu.Unlock()
	return dup
}

func (w *turnBridge) onUsage(cumulative provider.Usage) {
	if w.consumeEvUsage(cumulative) {
		// oneTurn emits EvUsage immediately before invoking OnUsage with the
		// exact same cumulative totals; EvUsage already ran estimateContext
		// and appended the WAL usage row.
		return
	}
	cp := cumulative
	// estimateContext runs btdby4 over the full transcript+tools (SLOW on
	// big sessions — it runs on the worker, never the actor). Recover the
	// turn if counting panics: usage is telemetry, never worth a crash.
	var ctxCopy *SessionContext
	func() {
		defer func() { _ = recover() }()
		if w.agent != nil {
			ctxCopy = estimateContext(w.agent, w.modelInfo)
		}
	}()
	w.sendInbox(walAppendMsg{ev: walEvent{Type: walTypeUsage, Usage: &cp, Context: ctxCopy}})
}

func (w *turnBridge) clearCompactProgress() {
	w.emit(map[string]any{
		"type":      "agent_event",
		"hostId":    w.cfg.HostID,
		"sessionId": w.env.actorID,
		"event": map[string]any{
			"type":      "compact_progress",
			"text":      "",
			"turnIndex": w.snap.turnIndex,
		},
	})
}

func (w *turnBridge) autoCompact(cctx context.Context, esink func(core.AgentEvent)) error {
	if cctx.Err() != nil {
		return cctx.Err()
	}
	threshold := w.cfg.Settings.AutoCompactThreshold
	if w.env.cfg != nil {
		if liveCfg := w.env.cfg.load(); liveCfg != nil {
			threshold = liveCfg.Settings.AutoCompactThreshold
		}
	}
	// AutoCompactThreshold <= 0 means "Off" in UI (0% -> 100% unreserved):
	// disable proactive auto-compaction while leaving reactive IsContextOverflow active.
	if threshold <= 0 {
		return nil
	}
	// Sync model/options/system/tools/pending context from the actor BEFORE
	// snapshotting or compacting so step k+1's Prefix-Warm Forked Summarizer
	// shares the exact live prefix that step k+1's oneTurn will send. Steer
	// items remain staged in Queue (allowSteer=false) until BeforeRequest so
	// they stay visible/cancellable during compaction and land after summary.
	if err := w.refreshFromActor(cctx, false); err != nil {
		return err
	}
	curInfo, _ := w.curModel()
	effWindow := w.agent.EffectiveContextWindow(curInfo.ContextWindow)
	if effWindow <= 0 {
		return nil
	}
	_, _, msgs := w.agent.ContextSnapshot()
	if len(msgs) == 0 {
		return nil
	}
	if !w.agent.ShouldAutoCompactAt(effWindow, threshold) {
		// Speculative background FoldBlock preparation: once calibrated context
		// crosses ~72% of the auto-compact threshold, launch a single
		// non-blocking background goroutine to prepare the next Tier-1
		// FoldBlock so the later compaction commits in O(1) (~0ms stall).
		w.agent.MaybeStartSpeculativeFold(w.ctx, effWindow, threshold)
		return nil
	}
	w.declareWait("provider", time.Now().Add(tuneWaitProvider))
	defer w.declareWait("", time.Time{})
	beforeSig := w.lastFoldSig
	esink(core.EvToolProgress{Text: "Compacting older context…"})
	did, err := w.agent.MaybeAutoCompactAt(cctx, effWindow, threshold, func(string) {
		w.heartbeat()
		w.extendProviderWaitThrottled()
	})
	if err == nil && cctx.Err() != nil {
		err = cctx.Err()
	}
	if !did || err != nil || w.lastFoldSig == beforeSig {
		w.clearCompactProgress()
	}
	return err
}

// ---- event streaming ----

func (w *turnBridge) handleEvent(ev core.AgentEvent) {
	w.eventMu.Lock()
	defer w.eventMu.Unlock()
	if w.live != nil {
		w.live.track(ev)
		// V2-004: ship the compact live overlay to the actor when it changes
		// (tool starts/progress, thinking) so reconnect snapshots can restore
		// it. Non-blocking; a full inbox keeps the overlay pending for the
		// next change instead of stalling the stream.
		if s := w.live.snapshot(); s != nil {
			select {
			case w.env.inbox <- w.stamp(workerLiveMsg{gen: w.snap.gen, live: s}):
			case <-w.env.done:
			default:
				w.live.dirty = true
			}
		}
	}
	// Heartbeat: every stream/tool event proves the worker is alive, so a
	// long healthy stream never looks stale to the watchdog. Non-blocking:
	// a full inbox means the actor is back-pressured, not dead.
	w.heartbeat()
	payload := map[string]any{"type": "agent_event", "hostId": w.cfg.HostID, "sessionId": w.env.actorID}
	switch e := ev.(type) {
	case core.EvTurnStart:
		w.currentStep = e.Step
		payload["event"] = map[string]any{"type": "turn_start", "step": e.Step}
	case core.EvUserMessage:
		modeForSanitize := w.snap.options.Mode
		if isChildSessionKind(w.snap.sessionKind) {
			modeForSanitize = "talk"
		}
		payload["event"] = map[string]any{"type": "user_message", "message": sanitizeMessagesForFrontend(modeForSanitize, []provider.Message{e.Message})[0]}
	case core.EvAssistantMessage:
		w.declareWait("", time.Time{}) // response arrived: provider wait over
		payload["event"] = map[string]any{"type": "assistant_message", "message": e.Message}
	case core.EvAssistantStart:
		w.extendProviderWaitThrottled()
		payload["event"] = map[string]any{"type": "assistant_start", "messageId": e.ID}
	case core.EvTextDelta:
		w.extendProviderWaitThrottled()
		payload["event"] = map[string]any{"type": "text_delta", "delta": e.Delta}
	case core.EvReasoningDelta:
		w.extendProviderWaitThrottled()
		payload["event"] = map[string]any{"type": "reasoning_delta", "delta": e.Delta}
	case core.EvToolUseStart:
		w.extendProviderWaitThrottled()
		payload["event"] = map[string]any{"type": "tool_use_start", "id": e.ID, "name": e.Name}
	case core.EvToolUseArgs:
		w.extendProviderWaitThrottled()
		payload["event"] = map[string]any{"type": "tool_use_args", "id": e.ID, "delta": e.Delta}
	case core.EvToolUseEnd:
		w.extendProviderWaitThrottled()
		payload["event"] = map[string]any{"type": "tool_use_end", "id": e.ID}
	case core.EvToolProgress:
		if e.ID == "" {
			if e.Text != "" {
				w.declareWait("provider", time.Now().Add(tuneWaitProvider))
			} else {
				w.extendProviderWaitThrottled()
			}
		} else {
			wait := tuneWaitTool
			tname := w.toolNames[e.ID]
			if tname == "explore" || tname == "read" || tname == "inspect_images" {
				wait = max(wait, tuneWaitProvider)
			}
			if tname == "await_subagents" {
				wait = max(wait, awaitTimeout+2*tuneWatchEvery)
			}
			if skills.IsMCPTool(tname) {
				wait = max(wait, w.mcpToolWaitDuration(tname, w.toolArgs[e.ID]))
			}
			w.declareWait("tool", time.Now().Add(wait))
		}
		if e.Text == "" {
			// Internal liveness heartbeat from long-running tools (search, glob,
			// inspect, explore) or compaction/provider recovery: heartbeat +
			// wait extension above refreshed watchdog progress without emitting
			// empty WS frames.
			return
		}
		if e.ID == "" {
			payload["event"] = map[string]any{"type": "compact_progress", "text": e.Text}
		} else {
			payload["event"] = map[string]any{"type": "tool_progress", "id": e.ID, "text": e.Text}
		}
	case core.EvToolCall:
		if w.toolNames == nil {
			w.toolNames = make(map[string]string)
		}
		if w.toolArgs == nil {
			w.toolArgs = make(map[string]json.RawMessage)
		}
		w.toolNames[e.ID] = e.Name
		w.toolArgs[e.ID] = e.Args
		payload["event"] = map[string]any{"type": "tool_call", "id": e.ID, "name": e.Name, "args": e.Args}
	case core.EvToolResult:
		w.clearActiveApprovalToolForCall(e.ID)
		w.declareWait("", time.Time{}) // tool finished: declared wait over
		if w.toolArgs != nil {
			delete(w.toolArgs, e.ID)
		}
		if isChildSessionKind(w.snap.sessionKind) && w.env.subagents != nil {
			w.env.subagents.OnChildToolResult(w.env.actorID, w.toolNames[e.ID], e.Result.IsError)
		}
		if toolName := w.toolNames[e.ID]; (toolName == "bash" || toolName == "run_code") && !e.Result.IsError {
			det, _ := e.Details.(map[string]any)
			if det == nil || det["background_job_id"] == nil {
				w.mutationSeq++
			}
		}
		// Eagerly persist tool-result image bytes to CAS (idempotent) before
		// emitting the live tool_result event so clicking a live ImageReadCard
		// can immediately hydrate full-resolution pixels via get_blob before
		// the turn completes.
		if w.env.store != nil && w.env.store.cas != nil {
			for _, c := range e.Result.Content {
				if ib, ok := c.(provider.ImageBlock); ok && len(ib.Data) > 0 {
					mime := ib.MediaType
					if mime == "" {
						mime = ib.MimeType
					}
					_, _ = w.env.store.cas.PutBytes(mime, ib.Data)
				}
			}
		}
		var sb strings.Builder
		for _, c := range e.Result.Content {
			if tb, ok := c.(provider.TextBlock); ok {
				sb.WriteString(tb.Text)
			}
		}
		contentStr := strings.ReplaceAll(sb.String(), tools.LinePrefixNotice, "")
		event := map[string]any{"type": "tool_result", "id": e.ID, "content": contentStr, "isError": e.Result.IsError, "startedAt": e.Result.StartedAt, "durationMs": e.Result.DurationMs}
		if w.tfc != nil && w.tfc.tracker.Count() > 0 {
			broadcastLiveChanges(w.emit, w.cfg.HostID, w.env.actorID, w.tfc)
			incoming := dropBrainTracked(w.tfc.tracker.Snapshot(), "", w.tfc.scratchDirs...)
			w.sendInbox(walAppendMsg{ev: walEvent{Type: walTypeIncoming, Incoming: redactTrackedFiles(incoming, w.redactSecretString)}})
		}
		if e.Details != nil {
			if raw, err := json.Marshal(e.Details); err == nil {
				event["details"] = json.RawMessage(raw)
			}
		}
		payload["event"] = event
	case core.EvToolExecutionStart:
		if w.toolNames == nil {
			w.toolNames = make(map[string]string)
		}
		if w.toolArgs == nil {
			w.toolArgs = make(map[string]json.RawMessage)
		}
		w.toolNames[e.ID] = e.Name
		w.toolArgs[e.ID] = e.Args
		// V2-001: foreground tool execution is a declared wait (bounded by
		// its own deadline; long commands detach to the BG supervisor).
		wait := tuneWaitTool
		if e.Name == "bg_await" {
			var args tools.BgAwaitArgs
			if json.Unmarshal(e.Args, &args) == nil {
				wait = max(wait, time.Duration(min(max(args.MaxWaitSeconds, 1), 3600)*float64(time.Second))+2*tuneWatchEvery)
			}
		}
		if e.Name == "bash" || e.Name == "run_code" {
			// Commands inside the foreground window are expected silence:
			// they detach at AutoBackgroundAfter, so the wait must cover
			// the detach deadline, not just the tool poll interval.
			wait = max(wait, tools.AutoBackgroundAfter+2*tuneWatchEvery)
		}
		if e.Name == "explore" || e.Name == "read" || e.Name == "inspect_images" {
			wait = max(wait, tuneWaitProvider)
		}
		if e.Name == "await_subagents" {
			// Extend wait past child's 15m approval timeout so watchdog never
			// kills a parent waiting on a child paused for human approval.
			wait = max(wait, awaitTimeout+2*tuneWatchEvery)
		}
		if skills.IsMCPTool(e.Name) {
			wait = max(wait, w.mcpToolWaitDuration(e.Name, e.Args))
		}
		if isChildSessionKind(w.snap.sessionKind) && w.env.subagents != nil {
			w.env.subagents.OnChildToolStart(w.env.actorID, e.Name, e.Args)
		}
		w.declareWait("tool", time.Now().Add(wait))
		payload["event"] = map[string]any{"type": "tool_execution_start", "id": e.ID, "startedAt": e.StartedAt}
	case core.EvUsage:
		// Same recover-guard as onUsage: counting must never kill a turn.
		var ctxUsage *SessionContext
		func() {
			defer func() { _ = recover() }()
			curModelInfo, _ := w.curModel()
			if counted := estimateContext(w.agent, curModelInfo); counted != nil {
				ctxUsage = counted
			}
		}()
		usageCopy := e.Cumulative
		w.recordEvUsage(usageCopy)
		w.sendInbox(walAppendMsg{ev: walEvent{Type: walTypeUsage, Usage: &usageCopy, Context: ctxUsage}})
		payload["event"] = map[string]any{"type": "usage", "usage": e.Usage, "cumulative": e.Cumulative, "context": ctxUsage}
	case core.EvTurnEnd:
		evMap := map[string]any{"type": "turn_end", "stop": string(e.Stop)}
		if fatal := w.fatalTurnErr(); fatal != nil {
			evMap["error"] = fatal.Error()
		} else if w.ctx.Err() != nil || w.vaultCancelled.Load() {
			evMap["cancelled"] = true
		} else if e.Err != nil {
			evMap["error"] = e.Err.Error()
		}
		evMap["usage"] = w.agent.LastTurnUsage()
		evMap["cumulative"] = w.agent.Cost()
		payload["event"] = evMap
	case core.EvRetry:
		w.declareWait("retry", time.Now().Add(e.Delay+2*tuneWatchEvery))
		errText := ""
		if e.Err != nil {
			errText = e.Err.Error()
		}
		payload["event"] = map[string]any{"type": "retry", "attempt": e.Attempt, "delayMs": int64(e.Delay / time.Millisecond), "error": errText}
	case core.EvDone:
		return
	default:
		return
	}
	if event, ok := payload["event"].(map[string]any); ok {
		event["turnIndex"] = w.snap.turnIndex
	}
	w.emit(payload)
}

func (w *turnBridge) maybeAutoTitle() {
	// Actor-lifetime auto-title: reads the first user text via a mailbox
	// round-trip, asks the model, and sends the rename back. Uses w.env.done
	// (actor lifetime) rather than w.ctx.Done() (single-turn cancel) so a
	// queued follow-up turn or Swarm wake starting right after Turn 1 never
	// aborts or drops Turn 1's in-flight title generation.
	if w.env.inbox == nil {
		return
	}
	reply := make(chan any, 1)
	select {
	case w.env.inbox <- w.stamp(workerTitleReqMsg{gen: w.snap.gen, Reply: reply}):
	case <-w.env.done:
		return
	}
	var tr workerTitleResult
	select {
	case r := <-reply:
		var ok bool
		tr, ok = r.(workerTitleResult)
		if !ok || tr.stale || tr.firstText == "" {
			return
		}
	case <-w.env.done:
		return
	case <-time.After(30 * time.Second):
		return
	}

	titleCtx, cancelTitle := context.WithCancel(context.Background())
	defer cancelTitle()
	if w.env.done != nil {
		go func() {
			select {
			case <-w.env.done:
				cancelTitle()
			case <-titleCtx.Done():
			}
		}()
	}

	modelInfo, modelID := w.curModel()
	title := autoTitleForModel(titleCtx, tr.firstText, w.client, modelInfo, modelID, w.env.actorID)
	if titleCtx.Err() != nil {
		return
	}
	w.sendInbox(workerTitleMsg{
		gen:       w.snap.gen,
		title:     title,
		original:  tr.original,
		firstText: tr.firstText,
	})
}

// buildTurnPrompt resolves attachments into images + context text.
func buildTurnPrompt(attachments []AttachmentRef, promptText string, attachmentIDs []string, mode string) (string, []provider.ImageBlock) {
	_ = mode
	var images []provider.ImageBlock
	var contextParts []string
	if len(attachmentIDs) > 0 {
		byID := map[string]AttachmentRef{}
		for _, a := range attachments {
			byID[a.ID] = a
		}
		const maxInlineChars = 48 * 1024
		for _, id := range attachmentIDs {
			ref, ok := byID[id]
			if !ok {
				continue
			}
			data, err := os.ReadFile(ref.Path)
			if err != nil {
				contextParts = append(contextParts, fmt.Sprintf("[Attachment %q could not be read: %s]", ref.Name, err.Error()))
				continue
			}
			if strings.HasPrefix(strings.ToLower(ref.Mime), "image/") {
				if len(data) > tools.MaxRawImageFileBytes {
					contextParts = append(contextParts, fmt.Sprintf("[Attached image %q omitted: exceeds 50MB limit]", ref.Name))
					continue
				}
				if norm, normErr := tools.NormalizeImage(data, ref.Mime); normErr == nil {
					images = append(images, provider.ImageBlock{
						MimeType:   norm.MimeType,
						Data:       norm.RawBytes,
						SourcePath: ref.Name,
						SHA256:     norm.SHA256,
						Width:      norm.Width,
						Height:     norm.Height,
						OrigWidth:  norm.OrigWidth,
						OrigHeight: norm.OrigHeight,
					})
					note := fmt.Sprintf("[Attached image: %s]", ref.Name)
					if len(norm.Hints) > 0 {
						note += "\n" + strings.Join(norm.Hints, "\n")
					}
					contextParts = append(contextParts, note)
				} else {
					contextParts = append(contextParts, fmt.Sprintf("[Attached image %q omitted: image normalization failed (%s)]", ref.Name, normErr.Error()))
				}
				continue
			}
			isText := isTextMime(ref.Mime, ref.Name)
			text := ""
			hasText := false
			if ref.TextPath != "" {
				if tdata, err := os.ReadFile(ref.TextPath); err == nil {
					text = string(tdata)
					hasText = true
				}
			}
			if !hasText && isText {
				text = string(data)
				hasText = true
			}
			if hasText {
				runes := []rune(text)
				note := ""
				if len(runes) > maxInlineChars {
					text = string(runes[:maxInlineChars])
					note = fmt.Sprintf(" (truncated to %d chars)", maxInlineChars)
				}
				contextParts = append(contextParts, fmt.Sprintf("[Attached file: %s%s]\n%s", ref.Name, note, text))
				continue
			}
			contextParts = append(contextParts, fmt.Sprintf("[Attached binary file: %s (%d bytes, stored at %s) — use tools to inspect it]", ref.Name, len(data), ref.Path))
		}
	}
	full := promptText
	if len(contextParts) > 0 {
		full += "\n\n" + strings.Join(contextParts, "\n\n")
	}
	_ = filetrack.TurnChanges{}
	return full, images
}

// runResumeWorker runs a crash-resume turn: same snapshot the supervisor
// built from disk + WAL replay, agent.Continue picks up the pending loop.
func runResumeWorker(env workerEnv, ctx context.Context, snap *workerSnapshot) {
	runTurnWorker(ctx, env, *snap)
}

func (w *turnBridge) curModel() (provider.Model, string) {
	w.modelMu.RLock()
	defer w.modelMu.RUnlock()
	m := w.modelInfo
	id := w.modelToUse
	if id == "" {
		id = m.ID
	}
	return m, id
}

func (w *turnBridge) resolveInspectImagesProvider() (provider.Client, provider.Model, string) {
	modelInfo, modelID := w.curModel()
	return w.newSubagentClient(modelInfo), modelInfo, modelID
}

func (w *turnBridge) ingestPDF(ctx context.Context, absPath string, progress func(string)) (tools.PDFIngestResult, error) {
	if w.env.pdfIngest == nil {
		return tools.PDFIngestResult{}, fmt.Errorf("pdf ingestion service unavailable")
	}
	modelInfo, modelID := w.curModel()
	return w.env.pdfIngest.Ingest(ctx, absPath, PDFIngestCallOpts{
		Client:    w.newSubagentClient(modelInfo),
		Model:     modelInfo,
		ModelID:   modelID,
		SessionID: w.env.actorID,
		OnUsage:   w.onSubagentUsage,
		Progress:  progress,
	})
}

func (w *turnBridge) newSubagentClient(model provider.Model) provider.Client {
	if strings.TrimSpace(w.cfg.GatewayURL) == "" && w.client != nil {
		return w.client
	}
	apiBase := gatewayAPIBase(w.cfg.GatewayURL)
	c := provider.WithHTTPClient(
		provider.NewGatewayAnthropic(w.cfg.APIKey, apiBase, model),
		provider.NewHTTPClientWithProxy(w.cfg.Settings.Insecure, w.cfg.Settings.HTTPProxy),
	)
	return casHydratingClient{inner: c, store: w.env.store}
}

func (w *turnBridge) runManualCompact(progress func(string)) error {
	w.declareWait("provider", time.Now().Add(tuneWaitProvider))
	defer w.declareWait("", time.Time{})
	history := w.agent.History()
	chain := w.agent.CompactionChain()
	baseIdx := w.agent.BaseMsgIdx()
	rawStart := 0
	if chain != nil && chain.KeepFrom > baseIdx {
		if local := chain.KeepFrom - baseIdx; local <= len(history) {
			rawStart = local
		}
	}
	unfolded := history[rawStart:]
	unfoldedTokens := provider.ContextTokens("", nil, unfolded)
	if unfoldedTokens < 2000 {
		_, err := w.agent.Compact(w.ctx, max(2, len(unfolded)*7/10), progress)
		return err
	}
	keepBudget := min(core.CompactionKeepRecentTokens, max(1, unfoldedTokens*45/100))
	_, err := w.agent.CompactToTokenBudget(w.ctx, keepBudget, progress)
	return err
}

func messageUserRecipient(sessionKind string) string {
	if sessionKind == SessionKindSubagent {
		return "parent"
	}
	return "user"
}

func (w *turnBridge) onMessageUser(ctx context.Context, message string) error {
	if w.snap.sessionKind == SessionKindSubagent && w.env.subagents != nil {
		return w.env.subagents.SendChildMessageToParent(ctx, w.env.actorID, message)
	}
	return nil
}

func (w *turnBridge) onSubagentUsage(delta provider.Usage) {
	if w.agent == nil {
		return
	}
	total, _ := w.agent.AddSubagentUsage(delta)
	w.handleEvent(core.EvUsage{Usage: delta, Cumulative: total})
}

func (w *turnBridge) sessionHistorySnapshot() tools.SessionHistorySnapshot {
	var msgs []provider.Message
	var chain *core.CompactionState
	baseIdx := w.snap.hotBaseMsgIdx
	if w.agent != nil {
		msgs = w.agent.History()
		chain = w.agent.CompactionChain()
		baseIdx = w.agent.BaseMsgIdx()
	} else {
		msgs = cloneMessages(w.snap.messages)
		chain = w.snap.compaction.Clone()
	}
	snap := buildSessionHistorySnapshot(msgs, chain, w.brainDir)
	snap.BaseMsgIdx = baseIdx
	total := baseIdx + len(msgs)
	snap.TotalMessages = total
	if baseIdx > 0 && w.env.store != nil && w.env.store.v2.HasV2Session(w.env.actorID) {
		sid := w.env.actorID
		st := w.env.store
		snap.LoadRange = func(start, end int) ([]provider.Message, error) {
			if start < 0 {
				start = 0
			}
			if end > total {
				end = total
			}
			if start >= end {
				return nil, nil
			}
			if start >= baseIdx {
				return append([]provider.Message(nil), msgs[start-baseIdx:end-baseIdx]...), nil
			}
			diskEnd := min(end, baseIdx)
			entries, err := st.v2.ReadTurnIndex(sid)
			if err != nil {
				return nil, err
			}
			firstTurn, lastTurn := 0, 0
			firstTurnBase := 0
			for _, e := range entries {
				if e.MsgCount() == 0 {
					continue
				}
				eEnd := e.LastMsgIdx + 1
				if eEnd <= start {
					continue
				}
				if e.FirstMsgIdx >= diskEnd {
					break
				}
				if firstTurn == 0 {
					firstTurn = e.TurnSeq
					firstTurnBase = e.FirstMsgIdx
				}
				lastTurn = e.TurnSeq
			}
			var out []provider.Message
			if firstTurn > 0 {
				tMsgs, _, rerr := st.v2.ReadTurnRange(sid, firstTurn, lastTurn)
				if rerr != nil {
					return nil, rerr
				}
				sOff := max(0, start-firstTurnBase)
				eOff := min(len(tMsgs), diskEnd-firstTurnBase)
				if eOff > sOff {
					out = append(out, tMsgs[sOff:eOff]...)
				}
			}
			if end > baseIdx {
				out = append(out, msgs[:end-baseIdx]...)
			}
			return out, nil
		}
		snap.StreamRange = func(start, end int, visit func(idx int, m provider.Message) bool) error {
			if start < 0 {
				start = 0
			}
			if end > total {
				end = total
			}
			if start >= end {
				return nil
			}
			if start < baseIdx {
				diskEnd := min(end, baseIdx)
				if entries, err := st.v2.ReadTurnIndex(sid); err == nil {
					for _, e := range entries {
						if e.MsgCount() == 0 {
							continue
						}
						eEnd := e.LastMsgIdx + 1
						if eEnd <= start {
							continue
						}
						if e.FirstMsgIdx >= diskEnd {
							break
						}
						tMsgs, _, rerr := st.v2.ReadTurnRange(sid, e.TurnSeq, e.TurnSeq)
						if rerr != nil {
							return rerr
						}
						for j, m := range tMsgs {
							gIdx := e.FirstMsgIdx + j
							if gIdx < start {
								continue
							}
							if gIdx >= diskEnd {
								break
							}
							if !visit(gIdx, m) {
								return nil
							}
						}
					}
				}
			}
			if end > baseIdx {
				hStart := max(0, start-baseIdx)
				hEnd := min(len(msgs), end-baseIdx)
				for i := hStart; i < hEnd; i++ {
					if !visit(baseIdx+i, msgs[i]) {
						return nil
					}
				}
			}
			return nil
		}
	}
	return snap
}

func buildSessionHistorySnapshot(msgs []provider.Message, chain *core.CompactionState, brainDir string) tools.SessionHistorySnapshot {
	snap := tools.SessionHistorySnapshot{
		Messages: msgs,
		BrainDir: brainDir,
	}
	if chain == nil {
		return snap
	}
	snap.KeepFrom = chain.KeepFrom
	if len(chain.ImageDigests) > 0 {
		snap.ImageDigests = maps.Clone(chain.ImageDigests)
	}
	if len(chain.Blocks) > 0 {
		snap.Blocks = make([]tools.SessionHistoryBlock, 0, len(chain.Blocks))
		for _, b := range chain.Blocks {
			var failed []string
			if len(b.FailedCommands) > 0 {
				failed = make([]string, 0, len(b.FailedCommands))
				for _, fc := range b.FailedCommands {
					line := fc.Command
					if fc.ExitCode != "" {
						line += " (exit " + fc.ExitCode + ")"
					}
					if fc.FirstError != "" {
						line += ": " + fc.FirstError
					}
					failed = append(failed, line)
				}
			}
			snap.Blocks = append(snap.Blocks, tools.SessionHistoryBlock{
				ID:               b.ID,
				Tier:             b.Tier,
				StartIdx:         b.StartIdx,
				EndIdx:           b.EndIdx,
				Topic:            b.Topic,
				Summary:          b.Summary,
				ReadFiles:        append([]string(nil), b.ReadFiles...),
				ModifiedFiles:    append([]string(nil), b.ModifiedFiles...),
				FailedCommands:   failed,
				RetiredByBlockID: b.RetiredByBlockID,
			})
		}
	} else if chain.KeepFrom > 0 && strings.TrimSpace(chain.PreviousSummary) != "" {
		snap.Blocks = []tools.SessionHistoryBlock{{
			ID:            "b1",
			Tier:          1,
			StartIdx:      0,
			EndIdx:        chain.KeepFrom,
			Summary:       chain.PreviousSummary,
			ReadFiles:     append([]string(nil), chain.ReadFiles...),
			ModifiedFiles: append([]string(nil), chain.ModifiedFiles...),
		}}
	}
	return snap
}

func (w *turnBridge) compactedFileAdvisory(absPath string) string {
	var msgs []provider.Message
	var chain *core.CompactionState
	baseIdx := w.snap.hotBaseMsgIdx
	if w.agent != nil {
		msgs = w.agent.History()
		chain = w.agent.CompactionChain()
		baseIdx = w.agent.BaseMsgIdx()
	} else {
		msgs = w.snap.messages
		chain = w.snap.compaction
	}
	return compactedFileAdvisoryForAt(w.sessionCWD, msgs, baseIdx, chain, absPath)
}

func canonicalAdvisoryPath(cwd, raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) && cwd != "" {
		p = filepath.Join(cwd, p)
	}
	p = filepath.ToSlash(filepath.Clean(p))
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

func wasFileReadInLiveTail(cwd string, tail []provider.Message, target string) bool {
	if target == "" || len(tail) == 0 {
		return false
	}
	readCallIDs := map[string]bool{}
	for _, msg := range tail {
		for _, c := range msg.Content {
			switch block := c.(type) {
			case provider.ToolCallBlock:
				if block.Name != "read" || block.ID == "" {
					continue
				}
				var args struct {
					Path string `json:"path"`
				}
				if json.Unmarshal(block.Arguments, &args) == nil && canonicalAdvisoryPath(cwd, args.Path) == target {
					readCallIDs[block.ID] = true
				}
			case provider.ToolResultBlock:
				if readCallIDs[block.CallID] && !block.IsError {
					return true
				}
			}
		}
	}
	return false
}

func compactedFileAdvisoryForAt(cwd string, history []provider.Message, baseMsgIdx int, state *core.CompactionState, absPath string) string {
	if state == nil {
		return ""
	}
	target := canonicalAdvisoryPath(cwd, absPath)
	if target == "" {
		return ""
	}
	totalLen := baseMsgIdx + len(history)

	active := state.ActiveBlocks()
	keepFrom := state.KeepFrom
	if len(active) > 0 {
		if keepFrom <= 0 {
			keepFrom = active[len(active)-1].EndIdx
		}
		if keepFrom < 0 || keepFrom > totalLen {
			return ""
		}
		localKeep := max(0, keepFrom-baseMsgIdx)
		if wasFileReadInLiveTail(cwd, history[localKeep:], target) {
			return ""
		}
		var refs []string
		lastID := ""
		for _, b := range active {
			op := ""
			for _, f := range b.ModifiedFiles {
				if canonicalAdvisoryPath(cwd, f) == target {
					op = "modified"
					break
				}
			}
			if op == "" {
				for _, f := range b.ReadFiles {
					if canonicalAdvisoryPath(cwd, f) == target {
						op = "read"
						break
					}
				}
			}
			if op == "" {
				continue
			}
			endDisp := max(b.StartIdx, b.EndIdx-1)
			ref := fmt.Sprintf("%s (%s, msgs #%d–#%d", b.ID, op, b.StartIdx, endDisp)
			if topic := strings.TrimSpace(b.Topic); topic != "" {
				if runes := []rune(topic); len(runes) > 48 {
					topic = strings.TrimSpace(string(runes[:48])) + "…"
				}
				ref += " — " + topic
			}
			ref += ")"
			refs = append(refs, ref)
			lastID = b.ID
		}
		if len(refs) == 0 {
			return ""
		}
		return fmt.Sprintf("Touched in compacted era %s and unread in live tail; run read or session_history (block_id=%q) before relying on stale assumptions.", strings.Join(refs, ", "), lastID)
	}

	if len(state.Blocks) == 0 && state.KeepFrom > 0 && state.KeepFrom <= totalLen && strings.TrimSpace(state.PreviousSummary) != "" {
		localKeep := max(0, state.KeepFrom-baseMsgIdx)
		if wasFileReadInLiveTail(cwd, history[localKeep:], target) {
			return ""
		}
		op := ""
		for _, f := range state.ModifiedFiles {
			if canonicalAdvisoryPath(cwd, f) == target {
				op = "modified"
				break
			}
		}
		if op == "" {
			for _, f := range state.ReadFiles {
				if canonicalAdvisoryPath(cwd, f) == target {
					op = "read"
					break
				}
			}
		}
		if op != "" {
			return fmt.Sprintf("Touched (%s) in compacted history (msgs #0–#%d) and unread in live tail; run read or session_history before relying on stale assumptions.", op, max(0, state.KeepFrom-1))
		}
	}
	return ""
}

func (w *turnBridge) setEagerBindings(m map[string]mcpToolBinding) {
	if w == nil {
		return
	}
	if len(m) == 0 {
		w.eagerBindingsPtr.Store(nil)
		return
	}
	cp := make(map[string]mcpToolBinding, len(m))
	for k, v := range m {
		cp[k] = v
	}
	w.eagerBindingsPtr.Store(&cp)
}

func (w *turnBridge) lookupEagerBinding(wireName string) (mcpToolBinding, bool) {
	if w == nil || wireName == "" {
		return mcpToolBinding{}, false
	}
	p := w.eagerBindingsPtr.Load()
	if p == nil {
		return mcpToolBinding{}, false
	}
	b, ok := (*p)[wireName]
	return b, ok
}

// mcpToolWaitDuration computes the declared watchdog wait for a foreground MCP
// tool call: max(tuneWaitTool, serverCallTimeout + 2*tuneWatchEvery).
func (w *turnBridge) mcpToolWaitDuration(toolName string, rawArgs json.RawMessage) time.Duration {
	serverRef := ""
	switch toolName {
	case "call_mcp_tool", "list_resources", "read_resource", "mcp_tool_schema":
		var in struct {
			ServerName string `json:"server_name"`
		}
		if len(rawArgs) > 0 && json.Unmarshal(rawArgs, &in) == nil {
			serverRef = in.ServerName
		}
	default:
		if b, ok := w.lookupEagerBinding(toolName); ok {
			serverRef = b.ServerID
		} else if b, ok := ResolveEagerWireTool(w.env.mcpSup, w.env.plugins, w.sessionCWD, toolName); ok {
			serverRef = b.ServerID
		}
	}
	callTimeout := ServerCallTimeout(w.env.mcpSup, w.env.plugins, w.sessionCWD, serverRef)
	return max(tuneWaitTool, callTimeout+2*tuneWatchEvery)
}
