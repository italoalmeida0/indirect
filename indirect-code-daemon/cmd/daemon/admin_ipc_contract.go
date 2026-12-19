package main

// Shared contract between the daemon's authenticated local Admin IPC server
// (admin_ipc.go) and the multi-call indirect-code CLI client (cli_*.go).
//
// Security invariant:
//   - admin-ipc.json lives inside <root> with 0600 permissions and is protected
//     by ProtectedDaemonRoots + IsHardBlockedDaemonSecretPath for all sessions.
//   - Normal agent sessions are additionally blocked from dialing the admin IPC
//     loopback port at the runner/unish/QJS jail layer.
//   - Only the local host user (terminal / external harness) and server-verified
//     harness_assistant sessions (via injected scoped env vars) can talk to it.
//   - No admin IPC route ever returns raw daemonToken, secrets.json/secrets.enc,
//     vault keys, mcp_secrets.json, or mcp_oauth_tokens.json.

const (
	adminIPCVersion          = 1
	adminIPCFileName         = "admin-ipc.json"
	adminIPCOfflineLockName  = "cli-offline.lock"
	envAdminIPCAddr          = "INDIRECT_ADMIN_IPC_ADDR"
	envAdminIPCToken         = "INDIRECT_ADMIN_IPC_TOKEN"
	envIndirectBin           = "INDIRECT_BIN"
	envIndirectDataDir       = "INDIRECT_DATA_DIR"
	envIndirectRootDir       = "INDIRECT_ROOT_DIR"
	SessionKindHarnessAssist = "harness_assistant"
)

// adminIPCDescriptor is written atomically (0600) to <root>/admin-ipc.json by
// the live worker daemon and removed on clean exit only if still owned by this PID.
type adminIPCDescriptor struct {
	Version         int    `json:"version"`
	PID             int    `json:"pid"`
	ProcessIdentity string `json:"processIdentity,omitempty"`
	OwnerID         string `json:"ownerId"`
	Slot            string `json:"slot"`
	DataDir         string `json:"dataDir"`
	RootDir         string `json:"rootDir"`
	DaemonVersion   string `json:"daemonVersion"`
	Addr            string `json:"addr"`
	Token           string `json:"token"`
	StartedAt       int64  `json:"startedAt"`
}

// adminIPCError is the canonical error envelope returned by admin IPC routes
// and CLI --json failure responses.
type adminIPCError struct {
	OK       bool   `json:"ok"`
	Code     string `json:"code,omitempty"`
	Error    string `json:"error"`
	NextStep string `json:"nextStep,omitempty"`
	ExitCode int    `json:"exitCode,omitempty"`
	Findings []any  `json:"findings,omitempty"`
}

// doctorIssue describes a single concrete finding inside a doctorCheck.
type doctorIssue struct {
	Severity    string            `json:"severity"` // "error" | "warning" | "info"
	Code        string            `json:"code"`
	Cause       string            `json:"cause"`
	Measured    string            `json:"measured,omitempty"`
	Expected    string            `json:"expected,omitempty"`
	Remedy      string            `json:"remedy,omitempty"`
	Recommended bool              `json:"recommended,omitempty"`
	Fields      map[string]string `json:"fields,omitempty"`
}

// doctorCheck is one subsystem check in a DoctorReport.
type doctorCheck struct {
	ID          string        `json:"id"`
	Category    string        `json:"category"`
	Status      string        `json:"status"` // "ok" | "warning" | "fail"
	Summary     string        `json:"summary"`
	DurationMs  int64         `json:"durationMs"`
	Issues      []doctorIssue `json:"issues,omitempty"`
	Remediation string        `json:"remediation,omitempty"`
}

// doctorReport is the canonical flat JSON output of `indirect-code doctor`.
// Checks are sorted error/fail first, then warning, then ok so bounded outputs
// never truncate real failures.
type doctorReport struct {
	SchemaVersion int           `json:"schemaVersion"`
	GeneratedAt   string        `json:"generatedAt"`
	Mode          string        `json:"mode"`          // "online" | "offline"
	OverallStatus string        `json:"overallStatus"` // "ok" | "warning" | "fail"
	Version       string        `json:"version"`
	RootDir       string        `json:"rootDir"`
	DataDir       string        `json:"dataDir"`
	Slot          string        `json:"slot,omitempty"`
	Checks        []doctorCheck `json:"checks"`
	AppliedFixes  []string      `json:"appliedFixes,omitempty"`
	BackupDir     string        `json:"backupDir,omitempty"`
	NextStep      string        `json:"nextStep,omitempty"`
}

// sessionInspectReport describes the forensic state of a single session on disk
// (meta.json + WAL + runner state + dangling tool calls).
type sessionInspectReport struct {
	SessionID          string   `json:"sessionId"`
	Exists             bool     `json:"exists"`
	Title              string   `json:"title,omitempty"`
	CWD                string   `json:"cwd,omitempty"`
	Mode               string   `json:"mode,omitempty"`
	SessionKind        string   `json:"sessionKind,omitempty"`
	Status             string   `json:"status,omitempty"`
	ActiveInDaemon     bool     `json:"activeInDaemon"`
	MessageCount       int      `json:"messageCount"`
	MetaValid          bool     `json:"metaValid"`
	MetaError          string   `json:"metaError,omitempty"`
	WALExists          bool     `json:"walExists"`
	WALLines           int      `json:"walLines"`
	WALCorruptLines    int      `json:"walCorruptLines"`
	WALTornTail        bool     `json:"walTornTail"`
	DanglingToolCalls  []string `json:"danglingToolCalls,omitempty"`
	OrphanRunnerStates []string `json:"orphanRunnerStates,omitempty"`
	Issues             []string `json:"issues,omitempty"`
	NextStep           string   `json:"nextStep,omitempty"`
}

// sessionRepairRequest controls non-destructive session repair.
type sessionRepairRequest struct {
	DryRun             bool `json:"dryRun,omitempty"`
	ResetStatus        bool `json:"resetStatus,omitempty"`
	DropCorruptTail    bool `json:"dropCorruptTail,omitempty"`
	CloseDanglingTools bool `json:"closeDanglingTools,omitempty"`
}

// sessionRepairResult summarizes what a repair changed (or would change under DryRun).
type sessionRepairResult struct {
	OK        bool     `json:"ok"`
	Code      string   `json:"code,omitempty"`
	SessionID string   `json:"sessionId"`
	DryRun    bool     `json:"dryRun"`
	Changed   bool     `json:"changed"`
	BackupDir string   `json:"backupDir,omitempty"`
	Actions   []string `json:"actions,omitempty"`
	Error     string   `json:"error,omitempty"`
	NextStep  string   `json:"nextStep,omitempty"`
}

// Shared cross-file function signatures implemented in cli_doctor.go / cli_sessions.go
// and called by admin_ipc.go:
//   - runDoctorOnDisk(rootDir, dataDir, slot string, online bool, liveSkillErrs map[string]string, activeSessionIDs map[string]bool, fix, dryRun bool) doctorReport
//   - inspectSessionOnDisk(rootDir, dataDir, sessionID string, activeInDaemon bool) sessionInspectReport
//   - backupSessionOnDisk(dataDir, sessionID string) (backupDir string, err error)
//   - repairSessionOnDisk(rootDir, dataDir, sessionID string, activeInDaemon bool, req sessionRepairRequest) sessionRepairResult
//   - redactConfigForAdmin(cfg *DaemonConfig) map[string]any
//   - tailRedactedLog(rootDir, source string, lines int, grepPat string) ([]string, string, error)
//   - maybeRunCLI(args []string) (handled bool, exitCode int)

