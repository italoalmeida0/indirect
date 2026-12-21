// Package apps implements the Personal Apps runtime for Indirect Code v3:
// manifest validation, strict vector SVG icon sanitization, on-disk atomic
// storage, transactional local AppDB, 5-field cron scheduling, capability
// enforcement, and the isolated QuickJS --app-server runtime.
package apps

// CurrentManifestSchemaVersion is the canonical manifest schema version.
const CurrentManifestSchemaVersion = 1

// AppCategory classifies a Personal App in the launcher and catalog.
type AppCategory string

const (
	CategoryGames        AppCategory = "games"
	CategoryDashboards   AppCategory = "dashboards"
	CategoryProductivity AppCategory = "productivity"
	CategoryAITools      AppCategory = "ai-tools"
	CategoryUtilities    AppCategory = "utilities"
	CategoryMedia        AppCategory = "media"
)

// AppBackendMode controls the lifecycle of an app's QuickJS backend process.
type AppBackendMode string

const (
	BackendNone     AppBackendMode = "none"
	BackendOnDemand AppBackendMode = "on-demand"
	BackendAlwaysOn AppBackendMode = "always-on"
)

// AppRuntimeStatus describes the live state of an app backend process.
type AppRuntimeStatus string

const (
	RuntimeIdle     AppRuntimeStatus = "idle"
	RuntimeStarting AppRuntimeStatus = "starting"
	RuntimeRunning  AppRuntimeStatus = "running"
	RuntimeSleeping AppRuntimeStatus = "sleeping"
	RuntimeStopped  AppRuntimeStatus = "stopped"
	RuntimeCrashed  AppRuntimeStatus = "crashed"
)

// AppPhase describes the build/lifecycle state persisted in .meta/state.json.
type AppPhase string

const (
	PhaseDraft    AppPhase = "draft"
	PhaseBuilding AppPhase = "building"
	PhaseReady    AppPhase = "ready"
	PhaseError    AppPhase = "error"
)

// AppBuildStageId identifies a stage during app creation or iteration.
type AppBuildStageId string

const (
	BuildStageManifest AppBuildStageId = "manifest"
	BuildStageBackend  AppBuildStageId = "backend"
	BuildStageFrontend AppBuildStageId = "frontend"
	BuildStageVerify   AppBuildStageId = "verify"
	BuildStageReady    AppBuildStageId = "ready"
)

// AppFsAccessMode controls the filesystem capability boundary of an app backend.
type AppFsAccessMode string

const (
	FsModeSandbox AppFsAccessMode = "sandbox"
	FsModeFolders AppFsAccessMode = "folders"
	FsModeFullPC  AppFsAccessMode = "full-pc"
)

// AppFsPathRule grants read or read-write access to one host folder when
// AppFsCapabilities.Mode is FsModeFolders.
type AppFsPathRule struct {
	Path   string `json:"path"`
	Access string `json:"access"` // "read" | "read-write"
}

// AppScheduleSpec declares one recurring cron job handled by the app backend.
type AppScheduleSpec struct {
	ID      string `json:"id"`
	Cron    string `json:"cron"`
	Handler string `json:"handler"`
	Label   string `json:"label,omitempty"`
}

// AppNetworkCapabilities declares outbound network permissions.
type AppNetworkCapabilities struct {
	AllowAllHttps bool     `json:"allowAllHttps,omitempty"`
	Domains       []string `json:"domains,omitempty"`
	LocalNetwork  bool     `json:"localNetwork,omitempty"`
}

// AppFsCapabilities declares filesystem access permissions.
type AppFsCapabilities struct {
	Mode  AppFsAccessMode `json:"mode,omitempty"`
	Paths []AppFsPathRule `json:"paths,omitempty"`
}

// AppCapabilities declares every privileged capability an app requires.
type AppCapabilities struct {
	AI            bool                   `json:"ai,omitempty"`
	Storage       bool                   `json:"storage,omitempty"`
	Notifications bool                   `json:"notifications,omitempty"`
	Shell         bool                   `json:"shell,omitempty"`
	Network       AppNetworkCapabilities `json:"network,omitempty"`
	FS            AppFsCapabilities      `json:"fs,omitempty"`
	Secrets       []string               `json:"secrets,omitempty"`
}

// AppFrontendSpec declares frontend entry metadata.
type AppFrontendSpec struct {
	Entry  string `json:"entry,omitempty"`
	Layout string `json:"layout,omitempty"`
}

// AppBackendSpec declares backend execution mode, resource limits, and schedules.
type AppBackendSpec struct {
	Mode           AppBackendMode    `json:"mode"`
	Entry          string            `json:"entry,omitempty"`
	MemoryMB       int               `json:"memoryMB,omitempty"`
	IdleTimeoutSec int               `json:"idleTimeoutSec,omitempty"`
	Schedules      []AppScheduleSpec `json:"schedules,omitempty"`
}

// AppManifest is persisted in <appDir>/manifest.json.
type AppManifest struct {
	SchemaVersion int             `json:"schemaVersion"`
	ID            string          `json:"id"`
	Name          string          `json:"name"`
	Description   string          `json:"description,omitempty"`
	Category      AppCategory     `json:"category"`
	Accent        string          `json:"accent,omitempty"`
	Icon          string          `json:"icon,omitempty"`
	Version       string          `json:"version,omitempty"`
	Frontend      AppFrontendSpec `json:"frontend,omitempty"`
	Backend       AppBackendSpec  `json:"backend,omitempty"`
	Capabilities  AppCapabilities `json:"capabilities,omitempty"`
}

// AppBuildProgress reports structured build progress while an app is building.
type AppBuildProgress struct {
	Stage     AppBuildStageId `json:"stage"`
	Label     string          `json:"label"`
	Detail    string          `json:"detail,omitempty"`
	Percent   int             `json:"percent"`
	UpdatedAt int64           `json:"updatedAt"`
}

// AppState is persisted in <appDir>/.meta/state.json.
type AppState struct {
	SessionID           string            `json:"sessionId,omitempty"`
	Phase               AppPhase          `json:"phase"`
	BuildProgress       *AppBuildProgress `json:"buildProgress,omitempty"`
	GrantedCapabilities AppCapabilities   `json:"grantedCapabilities,omitempty"`
	BuildHash           string            `json:"buildHash,omitempty"`
	CreatedAt           int64             `json:"createdAt"`
	UpdatedAt           int64             `json:"updatedAt"`
	LastOpenedAt        int64             `json:"lastOpenedAt,omitempty"`
}

// AppRecord is the combined view sent in SignalDB `apps` pull payloads.
type AppRecord struct {
	ID                  string            `json:"id"`
	Manifest            AppManifest       `json:"manifest"`
	IconSvg             string            `json:"iconSvg,omitempty"`
	SessionID           string            `json:"sessionId,omitempty"`
	Phase               AppPhase          `json:"phase"`
	BuildProgress       *AppBuildProgress `json:"buildProgress,omitempty"`
	GrantedCapabilities AppCapabilities   `json:"grantedCapabilities,omitempty"`
	BuildHash           string            `json:"buildHash,omitempty"`
	CreatedAt           int64             `json:"createdAt"`
	UpdatedAt           int64             `json:"updatedAt"`
	LastOpenedAt        int64             `json:"lastOpenedAt,omitempty"`
	HasBackend          bool              `json:"hasBackend"`
	RuntimeStatus       AppRuntimeStatus  `json:"runtimeStatus"`
	RuntimeError        string            `json:"runtimeError,omitempty"`
	UptimeSec           int64             `json:"uptimeSec,omitempty"`
	PendingApproval     bool              `json:"pendingApproval"`
	HasSnapshot         bool              `json:"hasSnapshot"`
}

// LogLine is one structured line in <appDir>/data/logs/server.log.
type LogLine struct {
	TS      int64  `json:"ts"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

// DaemonProtectedDirs identifies Indirect daemon storage directories that an
// app runtime must never read, write, move, or delete (except its own
// carved-out appDir/filesDir).
type DaemonProtectedDirs struct {
	RootDir   string `json:"rootDir,omitempty"`
	DataDir   string `json:"dataDir,omitempty"`
	ConfigDir string `json:"configDir,omitempty"`
}

// FrontendBundle contains the source files under <appDir>/frontend/.
type FrontendBundle struct {
	Entry string            `json:"entry"`
	Files map[string]string `json:"files"`
}
