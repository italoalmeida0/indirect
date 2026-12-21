import { createContext, useContext, type JSX } from "solid-js";
import type { AppsRouteState, ChatMessage, HarnessStarterSource, McpServerSummary, PluginSummary, PluginsRouteState, Project, SessionSummary } from "./types";
import type { WorkspaceStatus } from "./viewTypes";
import type { Hosts } from "./hooks/useHosts";
import type { Relay } from "./hooks/useRelay";
import type { Mirror } from "./hooks/useMirror";
import type { Transcript } from "./hooks/useTranscript";
import type { SessionOptions } from "./hooks/useSessionOptions";
import type { Composer } from "./hooks/useComposer";
import type { Queue } from "./hooks/useQueue";
import type { Background } from "./hooks/useBackground";
import type { Projects } from "./hooks/useProjects";
import type { Workspace } from "./hooks/useWorkspace";
import type { Modals } from "./hooks/useModals";
import type { ReviewDomain } from "./hooks/useReview";
import type { ProjectFilesDomain } from "./hooks/useProjectFiles";
import type { Settings } from "./hooks/useSettings";
import type { Notice } from "./hooks/useNotice";
import type { TurnNotify } from "./hooks/useTurnNotify";
import type { PushSubscription } from "./hooks/usePushSubscription";
import type { PluginsDomain } from "./hooks/usePlugins";
import type { AppsDomain } from "./hooks/useApps";
import type { Subagents } from "./hooks/useSubagents";
import type { ChildInspector } from "./hooks/useChildInspector";
import type { SwarmDomain } from "./hooks/useSwarm";
import type { GoalDomain } from "./hooks/useGoal";
import type { ImageLightboxController, LightboxItem } from "./hooks/useImageLightbox";
import { contextDisplay, type GatewayModel } from "./context";

/** Solid contexts for Remote Code — replace the god-object
 * RemoteCodeViewCtx (260 fields) with 6 cohesive slices. Each component
 * consumes only what it needs; the page assembles values from hooks. */

export interface HostCtxValue extends Hosts {
  connectionState: Relay["connectionState"];
  wsOpen: () => boolean;
  /** Relay WS send (daemon commands), stamped with the active hostId. */
  send: Relay["send"];
  hostHasUnread?: (hostId: string) => boolean;
  anyOtherHostHasUnread?: () => boolean;
}

export interface SessionCtxValue extends Projects {
  sessions: Mirror["sessions"];
  projects: Mirror["projects"];
  activeSession: () => SessionSummary | null;
  currentProject: () => Project | null | undefined;
  activeSessionId: () => string;
  isHarnessAssistant?: () => boolean;
  harnessStarterSource?: () => HarnessStarterSource;
  createHarnessAssistantSession?: (source?: HarnessStarterSource) => void;
  isChildView?: () => boolean;
  rootSessionId?: () => string;
  parentSession?: () => SessionSummary | null;
  openChildSession?: (
    childSessionId: string,
    opts?: { parentSessionId?: string; closeSwarmPane?: boolean },
  ) => void;
  returnToParentSession?: () => void;
  draftMode: () => boolean;
  creatingSession: () => boolean;
  selectSession: (id: string, messageIdx?: number, opts?: { preserveView?: boolean }) => void;
  startNewConversation: (projectId?: string) => void;
  deleteSession: (id: string, e?: MouseEvent) => void;
  newestSessionProjectId: () => string;
  isSessionUnread?: (s: SessionSummary) => boolean;
  sessionAttentionLabel?: (s: SessionSummary) => string;
  workspace: Workspace["workspace"];
  workspaceBlocked: Workspace["workspaceBlocked"];
  workspacePath: Workspace["workspacePath"];
  workspaceState: Workspace["workspaceState"];
  checkWorkspace: Workspace["checkWorkspace"];
  newProjBtn: HTMLButtonElement | undefined;
  projBtn: HTMLButtonElement | undefined;
}

export interface TranscriptCtxValue
  extends Omit<Transcript, "saveEditMsg" | "regenerateMsg"> {
  saveEditMsg: (idx: number, m: ChatMessage) => Promise<void>;
  regenerateMsg: (idx: number) => Promise<void>;
}

export interface ComposerCtxValue extends Composer {
  activeModel: SessionOptions["activeModel"];
  activeModelName: () => string;
  /** Allowed gateway models currently available for this session/user. */
  models?: () => GatewayModel[];
  /** Refreshes the gateway model catalog on demand (e.g. from ModelPickerBody). */
  refreshModels?: () => Promise<void>;
  effort: SessionOptions["effort"];
  agentMode: SessionOptions["agentMode"];
  setAgentMode: SessionOptions["setAgentMode"];
  selectedSkills: SessionOptions["selectedSkills"];
  setSelectedSkills: SessionOptions["setSelectedSkills"];
  /** Replaces the session's active-skill set (persists via update_skills). */
  syncSkills: SessionOptions["syncSkills"];
  /** Mode the next create/configure will carry (locked for an existing
   * session, derived from the primary skill in draft). */
  pendingMode: SessionOptions["pendingMode"];
  /** Per-skill session usable override (ask/yolo/deny/inherit). Cycling
   * lives in the Mode & Skills popup, which edits a local draft. */
  skillUsables: SessionOptions["skillUsables"];
  /** Resolved approval mode ("ask" | "yolo"); yolo hides the permissions selector. */
  approvalMode: SessionOptions["approvalMode"];
  accessMode: SessionOptions["accessMode"];
  setAccessMode: SessionOptions["setAccessMode"];
  isFullAccess: SessionOptions["isFullAccess"];
  modeMenuOpen: SessionOptions["modeMenuOpen"];
  setModeMenuOpen: SessionOptions["setModeMenuOpen"];
  accessMenuOpen: SessionOptions["accessMenuOpen"];
  setAccessMenuOpen: SessionOptions["setAccessMenuOpen"];
  modeBtn: SessionOptions["modeBtn"];
  accessBtn: SessionOptions["accessBtn"];
  configureSession: SessionOptions["configureSession"];
  effortPickerBody: (onOpenModelPicker?: () => void) => JSX.Element;
  modelPickerBody: (withBackToEffort?: boolean) => JSX.Element;
  modelFilter?: () => string;
  setModelFilter?: (v: string) => void;
  activeContext: () => ReturnType<typeof contextDisplay>;
  addBtn: HTMLButtonElement | undefined;
  modelBtn: HTMLButtonElement | undefined;
}

export interface ModalCtxValue extends Modals, ReviewDomain, ProjectFilesDomain, Settings {
  lightboxOpen: () => boolean;
  lightboxItems: () => LightboxItem[];
  lightboxIndex: () => number;
  lightboxCompareEnabled: () => boolean;
  lightboxDataSwarm: () => boolean;
  openLightbox: ImageLightboxController["openLightbox"];
  setLightboxIndex: ImageLightboxController["setIndex"];
  closeLightbox: ImageLightboxController["closeLightbox"];
}

export interface UICtxValue extends Notice {
  daemonUpdate: import("./hooks/useDaemonUpdate").DaemonUpdate;
  turnNotify: TurnNotify;
  pushSub: PushSubscription;
  sidebarOpen: () => boolean;
  setSidebarOpen: (v: boolean | ((p: boolean) => boolean)) => void;
  anyOnlineHostHasUnread?: () => boolean;
  isMobile: () => boolean;
  historyView: () => boolean;
  setHistoryView: (v: boolean | ((p: boolean) => boolean)) => void;
  pluginsView: () => boolean;
  setPluginsView: (v: boolean | ((p: boolean) => boolean)) => void;
  openPluginsView: (route?: Partial<PluginsRouteState>) => void;
  pluginsRoute: () => PluginsRouteState;
  setPluginsRoute: (v: PluginsRouteState | ((p: PluginsRouteState) => PluginsRouteState)) => void;
  appsView?: () => boolean;
  setAppsView?: (v: boolean | ((p: boolean) => boolean)) => void;
  openAppsView?: (route?: Partial<AppsRouteState>) => void;
  appsRoute?: () => AppsRouteState;
  setAppsRoute?: (v: AppsRouteState | ((p: AppsRouteState) => AppsRouteState)) => void;
  closeSidebarOnMobile: () => void;
  closeMenus: () => void;
  verboseChat: () => boolean;
  setVerboseChat: (v: boolean) => void;
  hideToolMessages: () => boolean;
  setHideToolMessages: (v: boolean) => void;
  convWidth: () => "narrow" | "default" | "wide";
  setConvWidth: (v: "narrow" | "default" | "wide") => void;
  convWidthClass: () => string;
  /** Composer/TODO minimized (narrow vertical space). Global preference. */
  composerCollapsed: () => boolean;
  setComposerCollapsed: (v: boolean | ((p: boolean) => boolean)) => void;
  toggleComposerCollapsed: () => void;
  effortMenuOpen: () => boolean;
  setEffortMenuOpen: (v: boolean | ((p: boolean) => boolean)) => void;
  modelMenuOpen: () => boolean;
  setModelMenuOpen: (v: boolean | ((p: boolean) => boolean)) => void;
  modelFromEffort?: () => boolean;
  setModelFromEffort?: (v: boolean) => void;
  usageOpen: () => boolean;
  setUsageOpen: (v: boolean | ((p: boolean) => boolean)) => void;
  contextBtn: HTMLButtonElement | undefined;
}

function defineCtx<T>() {
  const Ctx = createContext<T>();
  const use = (): T => {
    const v = useContext(Ctx);
    if (!v) throw new Error("RemoteCode context used outside provider");
    return v;
  };
  return [Ctx, use] as const;
}

export interface SubagentsCtxValue extends Subagents {
  inspector: ChildInspector;
}

export type SwarmCtxValue = SwarmDomain;
export type GoalCtxValue = GoalDomain;

export const [HostCtx, useHost] = defineCtx<HostCtxValue>();
export const [SessionCtx, useSession] = defineCtx<SessionCtxValue>();
export const [TranscriptCtx, useTranscriptCtx] = defineCtx<TranscriptCtxValue>();
export const [TurnChangesCtx, useTurnChanges] = defineCtx<ReturnType<typeof import("./hooks/useTurnChanges").createTurnChanges>>();
export const [ComposerCtx, useComposerCtx] = defineCtx<ComposerCtxValue>();
export const [QueueCtx, useQueue] = defineCtx<Queue>();
export const [BackgroundCtx, useBackground] = defineCtx<Background>();
export const [SubagentsCtx, useSubagents] = defineCtx<SubagentsCtxValue>();
export const [SwarmCtx, useSwarm] = defineCtx<SwarmCtxValue>();
export const [GoalCtx, useGoalCtx] = defineCtx<GoalCtxValue>();
export const [PluginsCtx, usePluginsCtx] = defineCtx<PluginsDomain>();
export const [AppsCtx, useAppsCtx] = defineCtx<AppsDomain>();
export const [ModalCtx, useModal] = defineCtx<ModalCtxValue>();
export const [UICtx, useUI] = defineCtx<UICtxValue>();

export interface RemoteCodeProviderValue {
  host: HostCtxValue;
  session: SessionCtxValue;
  transcript: TranscriptCtxValue;
  turnChanges: ReturnType<typeof import("./hooks/useTurnChanges").createTurnChanges>;
  composer: ComposerCtxValue;
  queue: Queue;
  background: Background;
  subagents?: SubagentsCtxValue;
  swarm?: SwarmCtxValue;
  goal?: GoalCtxValue;
  plugins?: PluginsDomain;
  apps?: AppsDomain;
  modal: ModalCtxValue;
  ui: UICtxValue;
}

/** Single provider mounted by the page (values come from domain hooks). */
export function RemoteCodeProvider(props: RemoteCodeProviderValue & { children: JSX.Element }) {
  return (
    <HostCtx.Provider value={props.host}>
      <SessionCtx.Provider value={props.session}>
        <TranscriptCtx.Provider value={props.transcript}>
          <TurnChangesCtx.Provider value={props.turnChanges}>
            <ComposerCtx.Provider value={props.composer}>
              <QueueCtx.Provider value={props.queue}>
                <BackgroundCtx.Provider value={props.background}>
                  <SubagentsCtx.Provider value={props.subagents as SubagentsCtxValue}>
                    <SwarmCtx.Provider value={props.swarm as SwarmCtxValue}>
                      <GoalCtx.Provider value={props.goal as GoalCtxValue}>
                        <PluginsCtx.Provider value={props.plugins as PluginsDomain}>
                          <AppsCtx.Provider value={props.apps as AppsDomain}>
                            <ModalCtx.Provider value={props.modal}>
                              <UICtx.Provider value={props.ui}>{props.children}</UICtx.Provider>
                            </ModalCtx.Provider>
                          </AppsCtx.Provider>
                        </PluginsCtx.Provider>
                      </GoalCtx.Provider>
                    </SwarmCtx.Provider>
                  </SubagentsCtx.Provider>
                </BackgroundCtx.Provider>
              </QueueCtx.Provider>
            </ComposerCtx.Provider>
          </TurnChangesCtx.Provider>
        </TranscriptCtx.Provider>
      </SessionCtx.Provider>
    </HostCtx.Provider>
  );
}

// Re-export of types used in signatures above (avoids scattered imports).
export type { GatewayModel, SessionSummary, Project, WorkspaceStatus, PluginSummary, McpServerSummary, PluginsRouteState, AppsRouteState };
