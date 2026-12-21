import type { TranscriptCursor } from "./transcript/order";
import type { SessionContext } from "./context";
import type {
  AccessMode,
  ApprovalDecision,
  ApprovalRuleScope,
  MidTurnDelivery,
  PermissionCapability,
  PermissionEffect,
  PermissionRule,
} from "./utils/settingsValidation";
import type { QueuedMessage, TodoItem } from "./viewTypes";
import type { SessionKind } from "./store/sessions";

export type {
  AccessMode,
  ApprovalDecision,
  ApprovalRuleScope,
  PermissionCapability,
  PermissionEffect,
  PermissionRule,
};

/** Typed daemon protocol (WebSocket boundary).
 *
 * No validation dependencies (minimal deps): outbound envelopes are
 * verified by tsc at call sites (`send` only accepts `DaemonCommand`) and
 * inbound envelopes narrow in the dispatcher (`switch` over `DaemonEvent`).
 * Payloads (Go records: session/attachment/review) are intentionally
 * loose (`WireRecord`) — the single source of truth lives in the
 * daemon. `parseDaemonMessage` is the only place touching `JSON.parse`.
 */

export interface SecretEntry {
  name: string;
  value: string;
  ask: boolean;
}

export interface CommandBase {
  hostId?: string;
  requestId?: string;
  sessionId?: string;
  /** Sync-protocol id (pull request/response correlation). */
  id?: number;
}

/** One active skill on the create/configure wire: only active skills are
 * sent, sorted by priority (first = primary). `usable` rides only when it
 * differs from the skill module's original — omitted means inherit. */
export interface SkillChoiceWire {
  name: string;
  usable?: string;
}

export interface SessionChoice {
  model: string;
  effort: string;
  /** Base session mode ("agentic" | "talk"), derived by the frontend from
   * the lowest-priority selected skill. The daemon only validates the
   * enum (invalid falls back to "talk"). */
  mode: string;
  skills: SkillChoiceWire[];
  access: AccessMode;
}

export type WireSessionOptions = Omit<SessionChoice, "model">;

export interface HistoryWire {
  oldestTurn: number;
  newestTurn?: number;
  hasOlder: boolean;
  hasNewer?: boolean;
  totalTurns: number;
  firstIndex?: number;
  targetMsgIdx?: number;
}

export type DaemonCommand = CommandBase &
  (
  | { type: "get_session"; sessionId: string; requestId?: string; aroundMsgIdx?: number; aroundTurn?: number }
  | { type: "get_history"; sessionId: string; beforeTurn?: number; afterTurn?: number; aroundMsgIdx?: number; requestId?: string }
  | { type: "pull"; collection: string }
  | { type: "configure_session"; sessionId: string; model: string; options: WireSessionOptions }
  /** Granular skill edit: per-skill set/unset of active + usable plus a full
   * reorder for drag-to-sort. The daemon answers with a complete skills
   * snapshot (session_data). `order` renumbers priority by name order.
   * `usable` rides only when it differs from the skill module's original —
   * omitted means inherit (the daemon stores it verbatim, unvalidated). */
  | { type: "update_skills"; sessionId: string; set: Record<string, { active: boolean; usable?: string }>; unset: string[]; order: string[] }
  | { type: "prompt"; sessionId: string; requestId?: string; text: string; model: string; yolo: boolean; options: WireSessionOptions; attachmentIds: string[]; midTurnDelivery?: MidTurnDelivery }
  | { type: "queue_add"; sessionId: string; text: string; model: string; yolo: boolean; attachmentIds: string[]; delivery?: MidTurnDelivery; options?: WireSessionOptions }
  | { type: "queue_update"; sessionId: string; queueId: string; text: string; /** Omitted = attachments unchanged (partial update); [] = cleared; [ids] = replaced. */ attachmentIds?: string[] }
  | { type: "queue_remove"; sessionId: string; queueId: string }
  | { type: "queue_send_now"; sessionId: string; queueId: string }
  | { type: "queue_cancel_send"; sessionId: string; queueId: string }
  | { type: "queue_interrupt_now"; sessionId: string; queueId: string }
  | { type: "queue_reorder"; sessionId: string; queueIds: string[] }
  | { type: "queue_clear"; sessionId: string }
  | { type: "cancel"; sessionId: string }
  | { type: "bg_cancel"; jobId: string; sessionId: string }
  | { type: "fork_session"; sessionId: string; index: number; requestId?: string; editText?: string; model?: string; yolo?: boolean; options?: WireSessionOptions; attachmentIds?: string[] }
  | { type: "discard_and_resend"; sessionId: string; requestId?: string; turnId: number; text: string; model: string; yolo: boolean; options?: WireSessionOptions; attachmentIds?: string[] }
  | { type: "fork_and_resend"; sessionId: string; requestId?: string; turnId: number; text: string; model: string; yolo: boolean; options?: WireSessionOptions; attachmentIds?: string[] }
  | { type: "regenerate"; sessionId: string; index: number; text?: string; model: string; yolo: boolean; options?: WireSessionOptions }
  | { type: "edit_message"; sessionId: string; requestId?: string; index: number; text: string; model: string; yolo: boolean; options?: WireSessionOptions; regenerate: boolean; attachmentIds?: string[] }
  | { type: "create_session"; requestId: string; cwd: string; title: string; model: string; yolo?: boolean; sessionKind?: "harness_assistant"; options: WireSessionOptions }
  | { type: "delete_session"; sessionId: string }
  | { type: "rename_session"; sessionId: string; title: string }
  | { type: "toggle_pin"; sessionId: string }
  | { type: "mark_session_seen"; sessionId: string; seenSeq?: number }
  | {
      type: "set_goal";
      sessionId: string;
      requestId?: string;
      prompt?: string;
      text?: string;
      timeSpec?: string;
      time?: string;
      replace?: boolean;
      clearDeadline?: boolean;
      deadlineAt?: number;
      totalDurationMs?: number;
      attachmentIds?: string[];
      model?: string;
      yolo?: boolean;
      options?: WireSessionOptions;
    }
  | { type: "pause_goal"; sessionId: string; requestId?: string }
  | { type: "resume_goal"; sessionId: string; requestId?: string; model?: string }
  | { type: "clear_goal"; sessionId: string; requestId?: string }
  | { type: "get_goal"; sessionId: string; requestId?: string }
  | { type: "create_project"; path: string; requestId: string }
  | { type: "delete_project"; projectId: string }
  | { type: "browse_folders"; path: string; requestId: string }
  | { type: "browse_project_files"; requestId: string; projectId?: string; sessionId?: string; path?: string; showHidden?: boolean }
  | { type: "get_session_file"; requestId: string; sessionId?: string; projectId?: string; path: string }
  | { type: "cancel_file_read"; requestId: string }
  | { type: "upload_attachment"; requestId: string; sessionId: string; name: string; mime: string; data: string; text?: string }
  | { type: "search_files"; requestId: string; sessionId: string; projectId: string; query: string }
  | { type: "get_attachment"; sessionId: string; attachmentId: string }
  | { type: "get_blob"; sha256: string; requestId?: string; sessionId?: string }
  | { type: "get_session_image"; sessionId: string; path: string; requestId?: string }
  | { type: "get_widget"; sessionId: string; requestId: string; widgetId: string }
  | { type: "search"; query: string; limit: number; requestId?: string }
  | { type: "check_workspace"; requestId: string; sessionId: string; projectId?: string }
  | { type: "question_response"; sessionId: string; questionId: string; answers: string[][] }
  | { type: "convert_response"; sessionId: string; requestId: string; text?: string; error?: string }
  | { type: "tool_approval_response"; sessionId: string; callId: string; approved: boolean; always: boolean; decision: ApprovalDecision; ruleScope?: ApprovalRuleScope; feedback?: string }
  | { type: "subscribe_session"; sessionId: string }
  | { type: "unsubscribe_session"; sessionId: string }
  | { type: "cancel_subagent"; sessionId: string; childSessionId: string; kill?: boolean; requestId?: string }
  | { type: "cancel_subagents"; sessionId: string; requestId?: string }
  | { type: "steer_subagent"; sessionId: string; childSessionId: string; message: string; requestId?: string }
  | { type: "get_swarm"; sessionId: string; tail?: number; requestId?: string }
  | { type: "get_swarm_board"; sessionId: string; beforeSeq?: number; since?: number; fromSeq?: number; limit?: number; requestId?: string }
  | { type: "get_swarm_screenshot"; sessionId: string; path: string; requestId?: string }
  | { type: "swarm_kill_member"; sessionId: string; name: string; requestId?: string }
  | { type: "swarm_switch_model"; sessionId: string; name: string; model: string; requestId?: string }
  | { type: "swarm_steer_member"; sessionId: string; name: string; message: string; requestId?: string }
  | { type: "swarm_nudge_coordinator"; sessionId: string; text?: string; requestId?: string }
  | { type: "set_todos_open"; sessionId: string; open: boolean }
  | { type: "set_project_collapsed"; projectId: string; collapsed: boolean }
  | { type: "get_turn_changes"; sessionId: string; requestId?: string }
  | { type: "daemon_update_check" }
  | { type: "daemon_update_apply" }
  | { type: "daemon_update_toggle"; enabled: boolean }
  | {
      type: "plugin_install";
      requestId: string;
      sourceType: "local" | "git" | "archive";
      source: string;
      scope: "global" | "workspace";
      workspacePath?: string;
      mode?: "copy" | "link";
      ref?: string;
      subpath?: string;
      dir?: string;
      dryRun?: boolean;
      overwrite?: boolean;
    }
  | {
      type: "plugin_set_enabled";
      requestId: string;
      dir: string;
      scope: "builtin" | "global" | "workspace";
      workspacePath?: string;
      enabled: boolean;
    }
  | {
      type: "plugin_uninstall";
      requestId: string;
      dir: string;
      scope: "global" | "workspace";
      workspacePath?: string;
      purgeData?: boolean;
    }
  | {
      type: "plugin_set_variables";
      requestId: string;
      dir: string;
      scope: "builtin" | "global" | "workspace";
      workspacePath?: string;
      serverName?: string;
      variables: Record<string, string | null>;
      enableAfter?: boolean;
    }
  | {
      type: "plugin_validate";
      requestId: string;
      dir: string;
      scope: "builtin" | "global" | "workspace";
      workspacePath?: string;
    }
  | {
      type: "plugin_refresh";
      requestId: string;
      workspacePath?: string;
    }
  | {
      type: "get_plugin_detail";
      requestId: string;
      dir: string;
      scope: "builtin" | "global" | "workspace";
      workspacePath?: string;
    }
  | {
      type: "get_plugin_logo";
      requestId: string;
      dir: string;
      scope: "builtin" | "global" | "workspace";
      workspacePath?: string;
    }
  | {
      type: "set_workspace_trust";
      requestId: string;
      projectId?: string;
      path?: string;
      trusted: boolean;
    }
  | {
      type: "mcp_upsert_server";
      requestId: string;
      scope: "global" | "workspace";
      workspacePath?: string;
      serverName: string;
      config: Record<string, unknown>;
      secrets?: Record<string, string | null>;
      unsetSecrets?: string[];
    }
  | {
      type: "mcp_remove_server";
      requestId: string;
      scope: "global" | "workspace";
      workspacePath?: string;
      serverName: string;
    }
  | {
      type: "mcp_set_enabled";
      requestId: string;
      serverId: string;
      enabled: boolean;
    }
  | {
      type: "mcp_set_variables";
      requestId: string;
      serverId: string;
      values: Record<string, string | null>;
      unset?: string[];
    }
  | {
      type: "mcp_update_tool_policy";
      requestId: string;
      serverId: string;
      enabledTools?: string[];
      clearEnabledTools?: boolean;
      disabledTools?: string[];
      tools?: Record<string, { eager?: boolean; background?: "off" | "always" }>;
    }
  | {
      type: "mcp_refresh_server";
      requestId: string;
      serverId?: string;
    }
  | {
      type: "get_mcp_server_detail";
      requestId: string;
      serverId: string;
    }
  | {
      type: "mcp_oauth_start";
      requestId: string;
      serverId: string;
    }
  | {
      type: "mcp_oauth_complete";
      requestId: string;
      serverId: string;
      state: string;
      code?: string;
      error?: string;
      errorDescription?: string;
    }
  | {
      type: "mcp_oauth_signout";
      requestId: string;
      serverId: string;
    }
  | {
      type: "skill_validate";
      requestId: string;
      stem: string;
      source: string;
      previousStem?: string;
    }
  | {
      type: "skill_upsert";
      requestId: string;
      stem: string;
      source: string;
      createOnly?: boolean;
      previousStem?: string;
      enabled?: boolean;
    }
  | {
      type: "skill_delete";
      requestId: string;
      name?: string;
      stem?: string;
    }
  | {
      type: "skill_set_enabled";
      requestId: string;
      name: string;
      enabled: boolean;
    }
  | {
      type: "skill_set_plugin_enabled_all";
      requestId: string;
      pluginDir: string;
      enabled: boolean;
    }
  | {
      type: "get_skill_detail";
      requestId: string;
      name?: string;
      stem?: string;
    }
  | { type: "get_secrets"; requestId: string }
  | { type: "secrets_setup"; requestId: string; password: string }
  | { type: "secrets_unlock"; requestId: string; password: string }
  | { type: "secrets_lock"; requestId: string }
  | { type: "secrets_change_password"; requestId: string; currentPassword: string; newPassword: string }
  | { type: "secrets_recover"; requestId: string; recoveryKey: string; newPassword: string }
  | { type: "secrets_reset"; requestId: string }
  | { type: "set_secrets"; requestId: string; secrets: SecretEntry[] }
  | { type: "secrets_key_exchange"; requestId: string; clientPub: string }
  | { type: "secrets_sealed"; requestId: string; exchangeId: string; nonce: string; ciphertext: string }
  | { type: "secrets_unlock_cancel"; requestId?: string; sessionId?: string }
    | {
        type: "update_config";
        expectedRevision?: string;
        requestId: string;
        // Go keys (snake_case): translation of UI keys in useSettings.
      settings: Record<string, unknown>;
    }
  );

/** Raw payload from daemon (Go records: session/attachment/review).
 * Intentionally `any`: the source of truth lives in the daemon and these
 * objects were already `any` across all handlers. Strictness lives in envelopes
 * (commands/events), checked by tsc. */
export type WireRecord = any;

interface EventBase {
  transcript?: TranscriptCursor;
  hostId?: string;
}

export type AgentEvent = { turnIndex?: number; messageId?: string } & (
  | { type: "turn_start" }
  | { type: "todo_update"; items?: TodoItem[] }
  | { type: "user_message"; index: number; message: WireRecord }
  | { type: "assistant_message"; index?: number; message?: WireRecord }
  | { type: "assistant_start"; index?: number }
  | { type: "text_delta"; delta: string }
  | { type: "reasoning_delta"; delta?: string }
  | { type: "tool_use_start"; id: string; name: string }
  | { type: "tool_use_args"; id: string; delta: string }
  | { type: "tool_use_end"; id: string }
  | { type: "tool_execution_start"; id: string; startedAt: number }
  | { type: "tool_progress"; id: string; text?: string }
  | { type: "tool_call"; id: string; name: string; args?: unknown }
  | { type: "tool_result"; id: string; result?: string; content?: string; isError?: boolean; startedAt?: number; durationMs?: number; details?: any }
  | { type: "usage"; usage?: unknown; cumulative?: unknown; context?: SessionContext }
  | { type: "compact_progress"; text?: string }
  | { type: "turn_end"; usage?: unknown; cumulative?: unknown; cancelled?: boolean; stop?: string; error?: string }
  | { type: "turn_file_changes"; sessionId?: string; live?: boolean; balloon?: WireRecord }
  | { type: "done" }
  | { type: "retry"; index?: number; attempt?: number; delayMs?: number; error?: string }
  | { type: "error"; message?: string });


export type ProjectFileKind =
  | "dir"
  | "markdown"
  | "code"
  | "text"
  | "image"
  | "pdf"
  | "video"
  | "audio"
  | "binary";

export type SessionFileKind = Exclude<ProjectFileKind, "dir">;

export interface ProjectFileEntry {
  name: string;
  path: string;
  relPath: string;
  isDir: boolean;
  size?: number;
  modTimeMs?: number;
  ext?: string;
  kind: ProjectFileKind;
  protected?: boolean;
}

export type DaemonEvent = EventBase &
  (
    | { type: "relay_connected" }
    | { type: "prompt_accepted"; sessionId: string; requestId: string; queued?: boolean; delivery?: MidTurnDelivery; interrupting?: boolean }
    | { type: "host_status"; status?: string }
    | { type: "change"; collection: string }
    | { type: "config_updated"; requestId?: string; success?: boolean; error?: string; revision?: string }
    | { type: "session_forked"; requestId?: string; session?: WireRecord; resent?: boolean }
    | { type: "session_created"; requestId?: string; session?: WireRecord }
    | { type: "project_created"; requestId?: string; project?: WireRecord }
    | { type: "folders"; requestId?: string; error?: string; folders?: WireRecord[]; parent?: string; path?: string }
    | {
        type: "project_files";
        requestId?: string;
        root?: string;
        rootName?: string;
        path?: string;
        relPath?: string;
        parent?: string;
        entries?: ProjectFileEntry[];
        truncated?: boolean;
        error?: string;
      }
    | {
        type: "session_file_data";
        requestId?: string;
        sessionId?: string;
        path?: string;
        relPath?: string;
        name?: string;
        ext?: string;
        kind?: SessionFileKind | "directory";
        isDir?: boolean;
        mediaType?: string;
        size?: number;
        totalBytes?: number;
        streamBytes?: number;
        modTimeMs?: number;
        sha256?: string;
        width?: number;
        height?: number;
        truncated?: boolean;
        chunked?: boolean;
        encoding?: "base64" | "utf8-base64";
        totalChunks?: number;
        chunkSize?: number;
        text?: string;
        data?: string;
        error?: string;
      }
    | {
        type: "session_file_chunk";
        requestId?: string;
        sessionId?: string;
        chunkIndex: number;
        totalChunks: number;
        data?: string;
        done?: boolean;
        cancelled?: boolean;
        sha256?: string;
        error?: string;
      }
    | { type: "turn_file_changes"; sessionId: string; live?: boolean; balloon?: WireRecord }
    | { type: "turn_changes"; sessionId: string; requestId?: string; balloons?: WireRecord[]; live?: WireRecord }
    | { type: "attachment_uploaded"; requestId?: string; sessionId?: string; attachment?: WireRecord }
    | { type: "search_results"; requestId?: string; query?: string; results?: WireRecord[] }
    | { type: "notice"; message?: string; level?: string }
    | { type: "file_matches"; requestId: string; sessionId?: string; files?: string[]; error?: string; truncated?: boolean }
    | { type: "attachment_data"; requestId?: string; sessionId: string; attachment?: WireRecord }
    | { type: "blob_data"; requestId?: string; sessionId?: string; sha256?: string; mediaType?: string; mimeType?: string; data?: string; error?: string }
    | {
        type: "session_image_data";
        requestId?: string;
        sessionId?: string;
        path?: string;
        mediaType?: string;
        data?: string;
        sha256?: string;
        width?: number;
        height?: number;
        bytes?: number;
        error?: string;
      }
    | { type: "widget_data"; requestId?: string; sessionId?: string; widgetId?: string; widget?: WireRecord; found?: boolean; busy?: boolean; error?: string }
    | { type: "session_data"; requestId?: string; sessionId?: string; session?: WireRecord; subagents?: WireRecord[] }
    | { type: "session_renamed"; sessionId?: string; title?: string; auto?: boolean }
    | { type: "goal_updated"; sessionId?: string; goal?: WireRecord | null }
    | { type: "goal_data"; requestId?: string; sessionId?: string; op?: string; goal?: WireRecord | null; message?: string }
    | { type: "session_truncated"; sessionId?: string; keepIndex?: number }
    | { type: "session_content"; sessionId?: string; requestId?: string; page?: boolean; direction?: "older" | "newer" | "around"; history?: HistoryWire; fileBalloons?: WireRecord[]; messages?: unknown[]; compaction?: unknown }
    | {
        type: "session_status";
        sessionId?: string;
        status?: string;
        activeChildren?: boolean;
        goalActive?: boolean;
        turn?: WireRecord;
        parentSessionId?: string;
        rootSessionId?: string;
        sessionKind?: SessionKind | (string & {});
      }
    | { type: "subagent_registered"; sessionId?: string; subagent?: WireRecord }
    | { type: "subagent_update"; sessionId?: string; subagent?: WireRecord }
    | { type: "subagent_finished"; sessionId?: string; subagent?: WireRecord }
    | { type: "subagent_action_result"; requestId?: string; sessionId?: string; childSessionId?: string; ok?: boolean; error?: string }
    | { type: "swarm_state"; requestId?: string; sessionId?: string; swarm?: WireRecord | null }
    | {
        type: "swarm_board_page";
        requestId?: string;
        sessionId?: string;
        swarmId?: string;
        messages?: WireRecord[];
        hasMore?: boolean;
        earliestSeq?: number;
        headSeq?: number;
      }
    | {
        type: "swarm_board_message";
        sessionId?: string;
        swarmId?: string;
        message?: WireRecord;
        headSeq?: number;
        screenshots?: WireRecord[];
      }
    | {
        type: "swarm_roster_update";
        sessionId?: string;
        swarmId?: string;
        title?: string;
        phase?: string;
        members?: WireRecord[];
        channels?: WireRecord[];
        replyAsk?: string;
      }
    | {
        type: "swarm_plan_update";
        sessionId?: string;
        swarmId?: string;
        plan?: WireRecord | null;
      }
    | {
        type: "swarm_stall";
        sessionId?: string;
        swarmId?: string;
        stallBanner?: WireRecord | null;
      }
    | {
        type: "swarm_screenshot_data";
        requestId?: string;
        sessionId?: string;
        swarmId?: string;
        path?: string;
        ok?: boolean;
        mediaType?: string;
        data?: string;
        sha256?: string;
        error?: string;
      }
    | {
        type: "swarm_action_result";
        requestId?: string;
        ok?: boolean;
        error?: string;
      }
    | { type: "daemon_update"; current?: string; available?: string; staged?: string; checkedAt?: number; autoUpdate?: boolean; mismatchWant?: string; mismatchGot?: string; mismatchAt?: number; error?: string }
    | { type: "update_failed"; reason?: string }
    | { type: "update_done"; version?: string }
    | { type: "session_compacted"; sessionId?: string; context?: SessionContext; messages?: unknown[]; auto?: boolean; compaction?: unknown; usage?: unknown }
    | { type: "workspace_status"; requestId?: string; workspace?: WireRecord }
    | {
        type: "question_request";
        sessionId?: string;
        parentSessionId?: string;
        rootSessionId?: string;
        agentName?: string;
        agentRole?: string;
        source?: "subagent" | "swarm";
        question?: WireRecord;
      }
    | { type: "question_resolved"; sessionId?: string; questionId: string }
    | { type: "question_error"; sessionId?: string; questionId: string; message?: string }
    | {
        type: "tool_approval_request";
        sessionId?: string;
        parentSessionId?: string;
        rootSessionId?: string;
        agentName?: string;
        agentRole?: string;
        source?: "subagent" | "swarm";
        callId: string;
        tool: string;
        args: unknown;
        deadline?: number;
        capability?: PermissionCapability;
        target?: string;
        reason?: string;
        risk?: "low" | "medium" | "high";
        accessMode?: AccessMode;
        guardKind?: "sensitive_daemon_read" | "shell_pipe_to_interpreter";
        proposedRule?: PermissionRule;
        alternateRule?: PermissionRule;
        canAllowSession?: boolean;
        canAllowAlways?: boolean;
      }
    | {
        type: "approval_resolved";
        sessionId?: string;
        parentSessionId?: string;
        rootSessionId?: string;
        swarmId?: string;
        sessionKind?: SessionKind | (string & {});
        agentName?: string;
        agentRole?: string;
        source?: "subagent" | "swarm";
        callId: string;
        approved?: boolean;
        decision?: ApprovalDecision;
        error?: string;
      }
    | { type: "convert_request"; sessionId?: string; requestId: string; filename: string; data: string }
    | { type: "convert_resolved"; sessionId?: string; requestId: string }
    | { type: "session_queue"; sessionId?: string; queue: QueuedMessage[] }
    | { type: "agent_event"; sessionId?: string; event?: AgentEvent; parentSessionId?: string; rootSessionId?: string; sessionKind?: SessionKind | (string & {}) }
    | {
        type: "system_notice";
        sessionId?: string;
        parentSessionId?: string;
        rootSessionId?: string;
        swarmId?: string;
        sessionKind?: SessionKind | (string & {});
        agentName?: string;
        agentRole?: string;
        text?: string;
        message?: string;
        level?: string;
      }
    | { type: "session_deleted"; sessionId?: string }
    | { type: "bg_output"; jobId?: string; sessionId?: string; text?: string; from?: number; fromByte?: number; total?: number; totalBytes?: number; seq?: number }
    | { type: "discard_and_resend_result"; sessionId?: string; hostId?: string; requestId?: string; ok?: boolean; code?: string; error?: string; queued?: boolean }
    | { type: "fork_and_resend_result"; sessionId?: string; hostId?: string; requestId?: string; ok?: boolean; code?: string; error?: string; newSessionId?: string }
    | { type: "edit_message_result"; sessionId?: string; hostId?: string; ok?: boolean; error?: string }
    | { type: "bg_task_registered"; sessionId?: string; jobId?: string; kind?: string; label?: string; command?: string; startedAt?: number }
    | { type: "bg_task_finished"; sessionId?: string; jobId?: string; status?: string; exitCode?: number }
    | { type: "plugin_install_result"; requestId?: string; ok?: boolean; dir?: string; plugin?: WireRecord; findings?: WireRecord[]; error?: string }
    | { type: "plugin_action_result"; requestId?: string; action?: string; ok?: boolean; dir?: string; enabled?: boolean; warning?: string; findings?: WireRecord[]; error?: string }
    | { type: "plugin_validation_result"; requestId?: string; dir?: string; ok?: boolean; findings?: WireRecord[]; error?: string }
    | { type: "plugin_detail"; requestId?: string; dir?: string; scope?: string; detail?: WireRecord; error?: string }
    | { type: "plugin_logo_data"; requestId?: string; dir?: string; scope?: string; mediaType?: string; data?: string; sha256?: string; error?: string }
    | { type: "workspace_trust_updated"; requestId?: string; ok?: boolean; projectId?: string; path?: string; trusted?: boolean; trustState?: string; error?: string }
    | { type: "mcp_action_result"; requestId?: string; action?: string; serverId?: string; ok?: boolean; error?: string }
    | { type: "mcp_server_detail"; requestId?: string; serverId?: string; detail?: WireRecord; error?: string }
    | { type: "mcp_oauth_authorize"; requestId?: string; serverId?: string; authorizeUrl?: string; state?: string; expiresAt?: number; error?: string }
    | { type: "skill_validation_result"; requestId?: string; ok?: boolean; stem?: string; errors?: string[]; warnings?: string[]; skill?: WireRecord }
    | { type: "skill_action_result"; requestId?: string; action?: string; name?: string; stem?: string; pluginDir?: string; enabled?: boolean; ok?: boolean; warnings?: string[]; error?: string; errors?: string[] }
    | { type: "skill_detail"; requestId?: string; name?: string; stem?: string; detail?: WireRecord; error?: string }
    | {
        type: "secrets_data";
        requestId?: string;
        configured?: boolean;
        locked?: boolean;
        recoveryAvailable?: boolean;
        count?: number;
        secrets?: SecretEntry[];
        error?: string;
      }
    | {
        type: "secrets_key_exchange_ok";
        requestId?: string;
        exchangeId?: string;
        daemonPub?: string;
        error?: string;
      }
    | {
        type: "secrets_sealed_data";
        requestId?: string;
        exchangeId?: string;
        nonce?: string;
        ciphertext?: string;
        error?: string;
      }
    | {
        type: "secrets_unlock_required";
        sessionId?: string;
        requestId?: string;
        reason?: "prompt" | "tool";
        toolName?: string;
        secretNames?: string[];
      }
    | {
        type: "secrets_unlock_resolved";
        sessionId?: string;
        requestId?: string;
        outcome?: "unlocked" | "cancelled" | "reset";
      }
    | { type: "error"; id?: number; requestId?: string; sessionId?: string; code?: string; message?: string; error?: string; replyTo?: string }
  );

/** Config pull item payload emitted by the daemon for `collection: "config"`. */
export interface DaemonConfigPullItem {
  id?: string;
  revision?: string;
  /** Daemon storage schema version (monotonic positive integer). */
  storageVersion?: number;
  storage_version?: number;
  name?: string;
  lastSelection?: { model: string; effort: string; mode?: string; access?: string; skills?: SkillChoiceWire[] };
  last_selection?: { model: string; effort: string; mode?: string; access?: string; skills?: SkillChoiceWire[] };
  settings?: Record<string, any>;
  mcpServers?: Record<string, any>;
  mcp_servers?: Record<string, any>;
  skills?: Record<string, any>;
  skillErrors?: string[];
  skillFileErrors?: unknown[];
  skill_file_errors?: unknown[];
  skillTemplates?: unknown[];
  skill_templates?: unknown[];
  secretsConfigured?: boolean;
  secrets_configured?: boolean;
  secretsLocked?: boolean;
  secrets_locked?: boolean;
  secretsCount?: number;
  secrets_count?: number;
  secretsRev?: number;
  secrets_rev?: number;
  [key: string]: unknown;
}

/** Sync pull response, correlated by its numeric id. */
export interface PullWireMessage {
  /** Older daemons omitted the discriminator. */
  type?: "pull-response";
  id: number;
  hostId: string;
  /** Pull collection, echoed by the daemon — the correlation guard rejects
   * a wrong-collection reply (audit bug 34). */
  collection?: string;
  items?: unknown[];
  error?: unknown;
  message?: string;
}

export type DaemonMessage = DaemonEvent | PullWireMessage;

/** Sync pull command (the only one with mandatory outbound `id`). */
export type PullCommand = Extract<DaemonCommand, { type: "pull" }>;
export type SessionStatusEvent = Extract<DaemonEvent, { type: "session_status" }>;
export type ToolApprovalRequestEvent = Extract<DaemonEvent, { type: "tool_approval_request" }>;
export type ProjectCreatedEvent = Extract<DaemonEvent, { type: "project_created" }>;
export type FoldersEvent = Extract<DaemonEvent, { type: "folders" }>;
export type ProjectFilesEvent = Extract<DaemonEvent, { type: "project_files" }>;
export type SessionFileDataEvent = Extract<DaemonEvent, { type: "session_file_data" }>;
export type SessionFileChunkEvent = Extract<DaemonEvent, { type: "session_file_chunk" }>;
export type SearchResultsEvent = Extract<DaemonEvent, { type: "search_results" }>;
export type AttachmentDataEvent = Extract<DaemonEvent, { type: "attachment_data" }>;
export type WorkspaceStatusEvent = Extract<DaemonEvent, { type: "workspace_status" }>;

/** Inbound boundary: object with recognizable envelope or null. */
export function parseDaemonMessage(data: unknown): DaemonMessage | null {
  if (typeof data !== "object" || data === null) return null;
  const m = data as Record<string, unknown>;
  if (typeof m.type === "string" || typeof m.id === "number") return data as DaemonMessage;
  return null;
}
