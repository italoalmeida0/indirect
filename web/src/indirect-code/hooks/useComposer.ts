import type { DaemonCommand, SkillChoiceWire } from "../daemon-protocol";
import {
  createEffect,
  createMemo,
  createSignal,
  onCleanup,
  type Setter,
} from "solid-js";
import { REASONING_LEVELS, SLASH_COMMANDS } from "../constants";
import { formatEffort, normalizeEffort } from "../utils/format";
import { sanitizeUserText } from "../live";
import { createMentions } from "./useMentions";
import { slashCommand } from "../utils/composerTokens";
import {
  normalizeMidTurnSend,
  type AccessMode,
  type MidTurnDelivery,
} from "../utils/settingsValidation";
import { createAttachmentDraft } from "./useAttachmentDraft";
import type { Transcript } from "./useTranscript";
import type { PluginsRouteState, SkillConfig } from "../types";

interface AcceptedReply {
  queued: boolean;
  delivery?: MidTurnDelivery;
  interrupting?: boolean;
}

class SilentPromptAbortError extends Error {
  constructor() {
    super("Prompt deferred pending vault unlock");
  }
}

/** Composer: prompt, attachments, slash palette, and sending (extracted
 * verbatim from RemoteCodePage — collaborators via params). */
export function createComposer(opts: {
  send: (payload: DaemonCommand) => void;
  isOpen: () => boolean;
  isDisposed: () => boolean;
  getSessionId: () => string;
  getHostId: () => string;
  getProjectId: () => string;
  getModel: () => string;
  getAvailableModels?: () => string[];
  getSkills?: () => Record<string, SkillConfig>;
  getDefaultMidTurnSend?: () => MidTurnDelivery;
  getOptions: () => {
    effort: string;
    mode: string;
    skills: SkillChoiceWire[];
    access: AccessMode;
  };
  isSessionRunning: () => boolean;
  isWorkspaceBlocked: () => boolean;
  checkWorkspace: () => void;
  isHostOnline: () => boolean;
  isHarnessAssistantSession?: () => boolean;
  isAppBuilderSession?: () => boolean;
  toast: (message: string, kind?: "ok" | "err") => void;
  t: Transcript;
  o: {
    configureSession: () => void;
    setActiveModel: (v: string) => void;
    setEffort: (v: string) => void;
    /** Opens the Mode & Skills picker (/skills). */
    setModeMenuOpen: (open: boolean) => void;
    /** Opens the Plugins & MCP page (/plugins, /mcp). */
    openPluginsView?: (route?: Partial<PluginsRouteState>) => void;
  };
  /** /clear: the page opens a fresh draft. */
  onClearConversation: () => void;
  /** No session: the page creates one in the active project. */
  onBeginConversation: () => void;
  isCreatingSession: () => boolean;
  /** Bare `/goal` (no args): open details drawer if a goal exists, or return false to show status/hint. */
  onGoalZeroArg?: () => boolean;
  /** Prompt/turn gate: prompts to unlock the encrypted secrets vault if text references `$[SECRET:...]$` while locked. */
  ensureSecretsUnlocked?: (text: string) => Promise<boolean>;
  onSecretsLockedReject?: (hostId: string, sessionId: string, retry: () => void) => void;
}) {
  const [inputPrompt, setInputPromptValue] = createSignal("");
  let currentSid: string | null = null;
  let currentHost = "";
  const DRAFT_DEBOUNCE_MS = 250;
  let pendingDraft: { host: string; sid: string; text: string } | null = null;
  let draftTimer: ReturnType<typeof setTimeout> | undefined;

  function draftScope(): string {
    const sid = opts.getSessionId();
    if (sid) return sid;
    return opts.isHarnessAssistantSession?.() ? "harness_assistant" : "new";
  }

  function draftKey(host: string, scope: string) {
    return `llmgw-draft:${host}:${scope || "new"}`;
  }

  function writeDraftNow(host: string, sid: string, text: string) {
    try {
      if (text) localStorage.setItem(draftKey(host, sid), text);
      else localStorage.removeItem(draftKey(host, sid));
    } catch {}
  }

  function flushDraft() {
    if (draftTimer !== undefined) {
      clearTimeout(draftTimer);
      draftTimer = undefined;
    }
    if (!pendingDraft) return;
    const { host, sid, text } = pendingDraft;
    pendingDraft = null;
    writeDraftNow(host, sid, text);
  }

  function scheduleDraftPersist(
    host: string,
    sid: string,
    text: string,
    immediate = false,
  ) {
    if (
      pendingDraft &&
      (pendingDraft.host !== host || pendingDraft.sid !== sid)
    ) {
      flushDraft();
    }
    if (immediate || !text) {
      if (draftTimer !== undefined) {
        clearTimeout(draftTimer);
        draftTimer = undefined;
      }
      pendingDraft = null;
      writeDraftNow(host, sid, text);
      return;
    }
    pendingDraft = { host, sid, text };
    if (draftTimer !== undefined) clearTimeout(draftTimer);
    draftTimer = setTimeout(() => {
      flushDraft();
    }, DRAFT_DEBOUNCE_MS);
  }

  function readLocalDraft(host: string, sid: string): string {
    if (pendingDraft && pendingDraft.host === host && pendingDraft.sid === sid) {
      return pendingDraft.text;
    }
    try {
      return localStorage.getItem(draftKey(host, sid)) || "";
    } catch {
      return "";
    }
  }

  if (typeof document !== "undefined") {
    const onVisibilityChange = () => flushDraft();
    document.addEventListener("visibilitychange", onVisibilityChange);
    onCleanup(() =>
      document.removeEventListener("visibilitychange", onVisibilityChange),
    );
  }
  if (typeof window !== "undefined") {
    window.addEventListener("pagehide", flushDraft);
    onCleanup(() => window.removeEventListener("pagehide", flushDraft));
  }
  onCleanup(() => flushDraft());

  // Persist at the edit boundary. A session switch and an explicit write can
  // happen in one batch (session_created); a later restore must not erase it.
  const setInputPrompt: Setter<string> = (value) => {
    const host = opts.getHostId(),
      sid = draftScope();
    if (
      currentSid !== null &&
      (host !== currentHost || sid !== currentSid)
    ) {
      flushDraft();
    }
    const previous =
      host === currentHost && sid === currentSid
        ? inputPrompt()
        : readLocalDraft(host, sid);
    const text = typeof value === "function" ? value(previous) : value;
    currentHost = host;
    currentSid = sid;
    setInputPromptValue(() => text);
    scheduleDraftPersist(host, sid, text, text === "");
    return text;
  };
  const mentions = createMentions({
    ...opts,
    text: inputPrompt,
    setText: setInputPrompt,
    inputId: "rc-composer",
  });
  const attachments = createAttachmentDraft(opts);
  const { pendingAttachments, uploadOneAttachment } = attachments;
  const [sending, setSending] = createSignal(false);

  const defaultMidTurnSend = () =>
    normalizeMidTurnSend(opts.getDefaultMidTurnSend?.());

  let submissionEpoch = 0;
  let pendingCreateGoal: {
    hostId: string;
    text: string;
    prefilledDraft?: string;
  } | null = null;
  let promptReply: {
    id: string;
    resolve: (res: AcceptedReply) => void;
    reject: (error: Error) => void;
  } | null = null;
  function notePromptReply(
    requestId: string | undefined,
    error?: string,
    accepted:
      | boolean
      | {
          queued?: boolean;
          delivery?: MidTurnDelivery;
          interrupting?: boolean;
        } = false,
    silent = false,
  ) {
    if (!promptReply || promptReply.id !== requestId) return false;
    const reply = promptReply;
    promptReply = null;
    if (error) {
      reply.reject(silent ? new SilentPromptAbortError() : new Error(error));
    } else if (typeof accepted === "boolean") {
      reply.resolve({
        queued: accepted,
        ...(accepted ? { delivery: "queue" } : {}),
      });
    } else {
      reply.resolve({
        queued: !!accepted?.queued,
        delivery: accepted?.delivery,
        interrupting: accepted?.interrupting,
      });
    }
    return true;
  }
  onCleanup(() => {
    pendingCreateGoal = null;
    promptReply?.reject(
      new Error("Conversation closed before prompt confirmation"),
    );
    promptReply = null;
  });

  function clearAttachments() {
    submissionEpoch++;
    pendingCreateGoal = null;
    promptReply?.reject(
      new Error("Conversation changed before prompt confirmation"),
    );
    promptReply = null;
    attachments.clearAttachments();
  }

  createEffect(() => {
    if (!opts.isOpen() || !opts.isHostOnline()) {
      pendingCreateGoal = null;
      attachments.cancelUploads();
      promptReply?.reject(
        new Error(
          "Connection lost before prompt confirmation. Check the conversation before sending again.",
        ),
      );
      promptReply = null;
    }
  });

  // Composer menus (addBtn anchor lives on the page, as before —
  // ref={ctx.x} copies the value, always undefined; semantics preserved).
  const [addContextOpen, setAddContextOpen] = createSignal(false);
  const [addContextSubView, setAddContextSubView] = createSignal<
    "main" | "effort" | "model" | "mode" | "access"
  >("main");
  createEffect(() => {
    if (!addContextOpen()) setAddContextSubView("main");
  });

  // Autocomplete Palette
  const [slashIndex, setSlashIndex] = createSignal(0);
  const [slashDismissed, setSlashDismissed] = createSignal("");

  type SlashCommandEntry = { cmd: string; icon: string; desc: string; args: string };
  const NO_SLASH_MATCHES: SlashCommandEntry[] = [];

  const allSlashCommands = createMemo<SlashCommandEntry[]>(() => {
    const skills = opts.getSkills?.();
    if (!skills) return SLASH_COMMANDS;
    const pluginCmds: SlashCommandEntry[] = [];
    for (const sk of Object.values(skills)) {
      if (!sk || typeof sk.name !== "string") continue;
      if (!sk.name.includes(":")) continue;
      if (sk.base || sk.enabled === false) continue;
      if (sk.disableSlashCommand || sk.usable === "never") continue;
      pluginCmds.push({
        cmd: `/${sk.name}`,
        icon: sk.icon || "iconoven:sparkles",
        desc:
          sk.description ||
          (sk.pluginDisplayName ? `${sk.pluginDisplayName} skill` : "Plugin skill"),
        args: "[prompt]",
      });
    }
    if (pluginCmds.length === 0) return SLASH_COMMANDS;
    pluginCmds.sort((a, b) => a.cmd.localeCompare(b.cmd));
    return [...SLASH_COMMANDS, ...pluginCmds];
  });

  // Palette visibility rules: open only while the head token is a partial
  // prefix of some command. An exact match hides it (Enter will run the
  // command); typing args (space) or a non-matching token hides it too.
  const slashMatches = createMemo(() => {
    const rawInput = inputPrompt();
    const len = rawInput.length;
    let start = 0;
    while (start < len && rawInput.charCodeAt(start) <= 32) start++;
    if (start >= len || rawInput.charCodeAt(start) !== 47) {
      return NO_SLASH_MATCHES;
    }
    if (!mentions.focused() || slashDismissed() === rawInput) {
      return NO_SLASH_MATCHES;
    }
    let end = len;
    while (end > start && rawInput.charCodeAt(end - 1) <= 32) end--;
    for (let i = start + 1; i < end; i++) {
      if (rawInput.charCodeAt(i) <= 32) return NO_SLASH_MATCHES;
    }
    const raw = rawInput.slice(start, end).toLowerCase();
    const commands = allSlashCommands();
    if (commands.some((sc) => sc.cmd.toLowerCase() === raw)) return NO_SLASH_MATCHES;
    const matches = commands.filter((sc) => sc.cmd.toLowerCase().startsWith(raw));
    return matches.length > 0 ? matches : NO_SLASH_MATCHES;
  });
  // Selection resets only when slash matches are active or closing.
  let hadSlashMatches = false;
  createEffect(() => {
    const count = slashMatches().length;
    if (count > 0 || hadSlashMatches) {
      setSlashIndex(0);
    }
    hadSlashMatches = count > 0;
  });

  // Accepts a palette pick: fills the composer with the full command and
  // hides the palette (an exact command is no longer a "match"). Focus
  // stays in the textarea so typing/Enter continues naturally.
  function pickSlash(cmd: string) {
    setInputPrompt(cmd + " ");
    try {
      const el = document.querySelector<HTMLTextAreaElement>("#rc-composer");
      el?.focus();
      el?.setSelectionRange(el.value.length, el.value.length);
    } catch {}
  }

  // Draft persistence (local only — drafts never leave this browser).
  // The composer text is saved to localStorage per host+session (or per
  // host for a not-yet-created conversation) and restored on switch.

  createEffect(() => {
    const sid = draftScope();
    const host = opts.getHostId();
    if (sid !== currentSid || host !== currentHost) {
      flushDraft();
      currentHost = host;
      currentSid = sid;
      setInputPromptValue(readLocalDraft(host, sid));
    }
  });

  // Routes /commands: UI-backed ones are handled locally (modals, silent
  // setters); recognized transcript commands go to the daemon. Returns true when fully handled.
  function routeSlash(text: string): boolean {
    const clean = text.trim();
    if (!clean.startsWith("/")) return false;
    const sp = clean.search(/\s/);
    const head = (sp < 0 ? clean : clean.slice(0, sp)).toLowerCase();
    const arg = (sp < 0 ? "" : clean.slice(sp + 1)).trim();
    switch (head) {
      case "/clear":
        opts.onClearConversation();
        return true;
      case "/model":
        if (!arg) {
          opts.toast(`Current model: ${opts.getModel()}`, "ok");
          return true;
        }
        if (
          opts.getAvailableModels &&
          !opts.getAvailableModels().includes(arg)
        ) {
          opts.toast("Choose a model from the gateway catalog", "err");
          return true;
        }
        opts.o.setActiveModel(arg);
        opts.o.configureSession();
        return true;
      case "/reasoning": {
        const lvl = normalizeEffort(arg);
        if (!lvl || !(REASONING_LEVELS as readonly string[]).includes(lvl)) {
          opts.toast(
            `Reasoning: ${formatEffort(opts.getOptions().effort)}`,
            "ok",
          );
          return true;
        }
        opts.o.setEffort(lvl);
        opts.o.configureSession();
        return true;
      }
      case "/skills":
        // Skills are managed in the Mode & Skills picker; the daemon has no
        // /skills command, so sending it down would start a model turn.
        if (opts.isHarnessAssistantSession?.()) {
          opts.toast("Mode and skills are locked for Harness Assistant sessions", "err");
          return true;
        }
        if (opts.isAppBuilderSession?.()) {
          opts.toast("Mode and skills are locked for app sessions", "err");
          return true;
        }
        opts.o.setModeMenuOpen(true);
        return true;
      case "/plugins":
        if (opts.o.openPluginsView) {
          opts.o.openPluginsView({ tab: "plugins" });
        } else {
          opts.toast("Plugins page is unavailable", "err");
        }
        return true;
      case "/mcp":
        if (opts.o.openPluginsView) {
          opts.o.openPluginsView({ tab: "mcps" });
        } else {
          opts.toast("MCP servers page is unavailable", "err");
        }
        return true;
      default:
        return false;
    }
  }

  async function sendPrompt() {
    if (
      pendingCreateGoal &&
      opts.getSessionId() &&
      opts.getHostId() === pendingCreateGoal.hostId
    ) {
      const staged = pendingCreateGoal;
      pendingCreateGoal = null;
      await sendGoalPrompt(staged.text, {
        prefilledDraft: staged.prefilledDraft,
      });
      return;
    }
    if (sending()) return;
    if (attachments.preparingAttachments()) {
      opts.toast("Wait for files to finish extracting", "err");
      return;
    }
    const preText = inputPrompt().trim();
    const preCmd = slashCommand(preText);
    // Local UI navigation commands work even when the host is offline or
    // workspace is blocked (matching the sidebar Plugins button).
    if (preCmd === "/plugins" || preCmd === "/mcp") {
      if (pendingAttachments().length) {
        opts.toast(
          "Send attachments in a message before running a command",
          "err",
        );
        return;
      }
      flushDraft();
      try {
        const sid = opts.getSessionId();
        if (sid)
          localStorage.removeItem(`llmgw-draft:${opts.getHostId()}:${sid}`);
      } catch {}
      if (routeSlash(preText)) {
        setInputPrompt("");
        return;
      }
    }
    if (opts.isWorkspaceBlocked()) {
      opts.checkWorkspace();
      return;
    }
    if (!opts.isOpen() || !opts.isHostOnline()) {
      opts.toast("Reconnect the host before sending a message", "err");
      return;
    }
    if (opts.isCreatingSession()) return;
    const text = preText;
    const sid = opts.getSessionId();
    const hostId = opts.getHostId();
    flushDraft();
    // Slash fast-path: UI commands resolve locally, transcript ops go down.
    // `/goal` bypasses this gate so it supports attachments, mid-turn live edits /
    // pause / resume / clear / status while running, draft-mode session creation,
    // and correlated `requestId` -> `prompt_accepted` / `error` handling.
    const cmd = slashCommand(text);
    const isGoalCmd = cmd === "/goal";
    let isGoalControlSubcmd = false;
    if (isGoalCmd) {
      const goalArg = text.slice("/goal".length).trim();
      const isGoalStatusCmd = /^status$/i.test(goalArg);
      if ((!goalArg || isGoalStatusCmd) && pendingAttachments().length === 0) {
        if (opts.onGoalZeroArg?.()) {
          setInputPrompt("");
          return;
        }
        opts.toast(
          "No active goal. Start one with /goal [duration] <objective>",
          "ok",
        );
        setInputPrompt("");
        return;
      }
      isGoalControlSubcmd = /^(pause|resume|clear|status)$/i.test(goalArg);
      if (isGoalControlSubcmd && !sid) {
        opts.toast(
          "No active goal in this conversation. Start one with /goal [duration] <objective>",
          "ok",
        );
        setInputPrompt("");
        return;
      }
    }
    if (cmd && !isGoalCmd) {
      if (pendingAttachments().length) {
        opts.toast(
          "Send attachments in a message before running a command",
          "err",
        );
        return;
      }
      try {
        if (sid)
          localStorage.removeItem(`llmgw-draft:${opts.getHostId()}:${sid}`);
      } catch {}
      if (routeSlash(text)) {
        setInputPrompt("");
        return;
      }
      if (!sid) {
        opts.onBeginConversation();
        return;
      }
      if (opts.isSessionRunning()) {
        opts.toast("Stop the current turn before running a command", "err");
        return;
      }
      opts.send({
        type: "prompt",
        sessionId: sid,
        text,
        model: opts.getModel(),
        yolo: opts.getOptions().access === "full",
        options: opts.getOptions(),
        attachmentIds: [],
      });
      setInputPrompt("");
      return;
    }
    if (!opts.getModel() && !isGoalControlSubcmd) {
      opts.toast("Configure a compatible model in the gateway first", "err");
      return;
    }
    if (!text && pendingAttachments().length === 0) return;
    if (text && opts.ensureSecretsUnlocked) {
      const unlocked = await opts.ensureSecretsUnlocked(text);
      if (!unlocked) return;
      if (
        opts.isDisposed() ||
        opts.getHostId() !== hostId ||
        opts.getSessionId() !== sid ||
        !opts.isOpen() ||
        !opts.isHostOnline()
      )
        return;
    }
    if (!sid) {
      pendingCreateGoal = null;
      opts.onBeginConversation();
      return;
    }

    // Upload pending attachments first so the daemon owns the bytes.
    let attachmentIds: string[] = [];
    const pending = pendingAttachments();
    const epoch = submissionEpoch;
    if (pending.some((a) => a.loading)) {
      opts.toast("Wait for files to finish extracting", "err");
      return;
    }
    setSending(true);
    try {
      if (pending.length > 0) {
        try {
          attachmentIds = await Promise.all(
            pending.map((a) => uploadOneAttachment(sid, a)),
          );
        } catch (e: any) {
          if (opts.getHostId() === hostId && opts.getSessionId() === sid) {
            opts.toast(e?.message || "Attachment upload failed", "err");
          }
          return;
        }
      }
      if (
        epoch !== submissionEpoch ||
        opts.isDisposed() ||
        opts.getHostId() !== hostId ||
        opts.getSessionId() !== sid ||
        !opts.isOpen() ||
        !opts.isHostOnline()
      )
        return;
      if (
        pending.some((a) => !pendingAttachments().some((p) => p.key === a.key))
      )
        return;
      // Options may have changed while attachments were uploading.
      const model = opts.getModel();
      const options = opts.getOptions();
      const cleanText = sanitizeUserText(text);
      const delivery = defaultMidTurnSend();
      // Keep the draft until the daemon acknowledges admission. Session
      // status and the user bubble come exclusively from daemon events.
      // The actor also decides whether to queue: browser status may lag
      // behind Stop or the final session-file commit.
      const requestId = crypto.randomUUID();
      let timer: ReturnType<typeof setTimeout> | undefined;
      const accepted = new Promise<AcceptedReply>((resolve, reject) => {
        promptReply = { id: requestId, resolve, reject };
        timer = setTimeout(
          () =>
            notePromptReply(
              requestId,
              "Prompt confirmation timed out. Check the conversation before sending again.",
            ),
          15000,
        );
      });
      opts.t.transcriptScroll.pin();
      try {
        opts.send({
          type: "prompt",
          requestId,
          sessionId: sid,
          text: cleanText,
          model,
          yolo: options.access === "full",
          options,
          attachmentIds,
          midTurnDelivery: delivery,
        });
        await accepted;
      } finally {
        clearTimeout(timer);
        if (promptReply?.id === requestId) promptReply = null;
      }
      if (
        epoch !== submissionEpoch ||
        opts.isDisposed() ||
        opts.getHostId() !== hostId ||
        opts.getSessionId() !== sid
      )
        return;
      if (inputPrompt().trim() === text) setInputPrompt("");
      for (const p of pending) attachments.removePendingAttachment(p.key);
    } catch (error) {
      if (error instanceof SilentPromptAbortError) {
        opts.onSecretsLockedReject?.(hostId, sid, () => void sendPrompt());
        return;
      }
      if (
        !opts.isDisposed() &&
        opts.getHostId() === hostId &&
        opts.getSessionId() === sid
      ) {
        opts.toast(
          error instanceof Error ? error.message : "Could not send message",
          "err",
        );
        opts.t.fetchSession(sid);
      }
    } finally {
      setSending(false);
    }
  }

  /**
   * Sends a `/goal ...` command constructed by StartGoalModal through the same
   * admission, attachment upload, secrets-unlock, and draft-mode session
   * creation pipeline as `sendPrompt`. Preserves the composer draft on cancel
   * or failure and clears it on acceptance only when it matches `prefilledDraft`.
   */
  async function sendGoalPrompt(
    commandText: string,
    goalOpts?: { prefilledDraft?: string },
  ): Promise<boolean> {
    const text = commandText.trim();
    if (!text) return false;
    if (sending()) return false;
    if (attachments.preparingAttachments()) {
      opts.toast("Wait for files to finish extracting", "err");
      return false;
    }
    if (opts.isWorkspaceBlocked()) {
      opts.checkWorkspace();
      return false;
    }
    if (!opts.isOpen() || !opts.isHostOnline()) {
      opts.toast("Reconnect the host before sending a message", "err");
      return false;
    }
    if (opts.isCreatingSession()) return false;
    if (!opts.getModel()) {
      opts.toast("Configure a compatible model in the gateway first", "err");
      return false;
    }
    const sid = opts.getSessionId();
    const hostId = opts.getHostId();
    flushDraft();
    if (opts.ensureSecretsUnlocked) {
      const unlocked = await opts.ensureSecretsUnlocked(text);
      if (!unlocked) return false;
      if (
        opts.isDisposed() ||
        opts.getHostId() !== hostId ||
        opts.getSessionId() !== sid ||
        !opts.isOpen() ||
        !opts.isHostOnline()
      ) {
        return false;
      }
    }
    if (!sid) {
      pendingCreateGoal = {
        hostId,
        text,
        prefilledDraft: goalOpts?.prefilledDraft,
      };
      opts.onBeginConversation();
      if (!opts.isCreatingSession() && !opts.getSessionId()) {
        pendingCreateGoal = null;
        return false;
      }
      return true;
    }

    let attachmentIds: string[] = [];
    const pending = pendingAttachments();
    const epoch = submissionEpoch;
    if (pending.some((a) => a.loading)) {
      opts.toast("Wait for files to finish extracting", "err");
      return false;
    }
    setSending(true);
    try {
      if (pending.length > 0) {
        try {
          attachmentIds = await Promise.all(
            pending.map((a) => uploadOneAttachment(sid, a)),
          );
        } catch (e: any) {
          if (opts.getHostId() === hostId && opts.getSessionId() === sid) {
            opts.toast(e?.message || "Attachment upload failed", "err");
          }
          return false;
        }
      }
      if (
        epoch !== submissionEpoch ||
        opts.isDisposed() ||
        opts.getHostId() !== hostId ||
        opts.getSessionId() !== sid ||
        !opts.isOpen() ||
        !opts.isHostOnline()
      ) {
        return false;
      }
      if (
        pending.some((a) => !pendingAttachments().some((p) => p.key === a.key))
      ) {
        return false;
      }
      const model = opts.getModel();
      const options = opts.getOptions();
      const cleanText = sanitizeUserText(text);
      const delivery = defaultMidTurnSend();
      const requestId = crypto.randomUUID();
      let timer: ReturnType<typeof setTimeout> | undefined;
      const accepted = new Promise<AcceptedReply>((resolve, reject) => {
        promptReply = { id: requestId, resolve, reject };
        timer = setTimeout(
          () =>
            notePromptReply(
              requestId,
              "Prompt confirmation timed out. Check the conversation before sending again.",
            ),
          15000,
        );
      });
      opts.t.transcriptScroll.pin();
      try {
        opts.send({
          type: "prompt",
          requestId,
          sessionId: sid,
          text: cleanText,
          model,
          yolo: options.access === "full",
          options,
          attachmentIds,
          midTurnDelivery: delivery,
        });
        await accepted;
      } finally {
        clearTimeout(timer);
        if (promptReply?.id === requestId) promptReply = null;
      }
      if (
        epoch !== submissionEpoch ||
        opts.isDisposed() ||
        opts.getHostId() !== hostId ||
        opts.getSessionId() !== sid
      ) {
        return false;
      }
      if (
        goalOpts?.prefilledDraft &&
        inputPrompt().trim() === goalOpts.prefilledDraft.trim()
      ) {
        setInputPrompt("");
      }
      for (const p of pending) attachments.removePendingAttachment(p.key);
      return true;
    } catch (error) {
      if (error instanceof SilentPromptAbortError) {
        opts.onSecretsLockedReject?.(
          hostId,
          sid,
          () => void sendGoalPrompt(commandText, goalOpts),
        );
        return true;
      }
      if (
        !opts.isDisposed() &&
        opts.getHostId() === hostId &&
        opts.getSessionId() === sid
      ) {
        opts.toast(
          error instanceof Error ? error.message : "Could not send message",
          "err",
        );
        opts.t.fetchSession(sid);
      }
      return false;
    } finally {
      setSending(false);
    }
  }

  /**
   * Sends a prompt originated from a Generative UI widget.
   * Deliberately isolated from the user's composer draft:
   *  - Never auto-executes slash commands (prefills instead).
   *  - Never uploads, dispatches, or clears pending draft attachments.
   *  - Never overwrites or clears text currently typed in the composer.
   */
  async function sendWidgetPrompt(rawText: string) {
    const text = rawText.trim();
    if (!text) return;
    if (text.trimStart().startsWith("/")) {
      setInputPrompt(text);
      return;
    }
    if (sending()) return;
    if (opts.isWorkspaceBlocked()) {
      opts.checkWorkspace();
      return;
    }
    if (!opts.isOpen() || !opts.isHostOnline()) {
      opts.toast("Reconnect the host before sending a message", "err");
      return;
    }
    if (opts.isCreatingSession()) return;
    if (!opts.getModel()) {
      opts.toast("Configure a compatible model in the gateway first", "err");
      return;
    }
    const sid = opts.getSessionId();
    const hostId = opts.getHostId();
    if (!sid) {
      setInputPrompt(text);
      return;
    }
    if (opts.ensureSecretsUnlocked) {
      const unlocked = await opts.ensureSecretsUnlocked(text);
      if (!unlocked) return;
      if (
        opts.isDisposed() ||
        opts.getHostId() !== hostId ||
        opts.getSessionId() !== sid ||
        !opts.isOpen() ||
        !opts.isHostOnline()
      )
        return;
    }
    const epoch = submissionEpoch;
    setSending(true);
    try {
      if (
        epoch !== submissionEpoch ||
        opts.isDisposed() ||
        opts.getHostId() !== hostId ||
        opts.getSessionId() !== sid ||
        !opts.isOpen() ||
        !opts.isHostOnline()
      )
        return;
      const model = opts.getModel();
      const options = opts.getOptions();
      const cleanText = sanitizeUserText(text);
      const delivery = defaultMidTurnSend();
      const requestId = crypto.randomUUID();
      let timer: ReturnType<typeof setTimeout> | undefined;
      const accepted = new Promise<AcceptedReply>((resolve, reject) => {
        promptReply = { id: requestId, resolve, reject };
        timer = setTimeout(
          () =>
            notePromptReply(
              requestId,
              "Prompt confirmation timed out. Check the conversation before sending again.",
            ),
          15000,
        );
      });
      opts.t.transcriptScroll.pin();
      try {
        opts.send({
          type: "prompt",
          requestId,
          sessionId: sid,
          text: cleanText,
          model,
          yolo: options.access === "full",
          options,
          attachmentIds: [],
          midTurnDelivery: delivery,
        });
        await accepted;
      } finally {
        clearTimeout(timer);
        if (promptReply?.id === requestId) promptReply = null;
      }
    } catch (error) {
      if (error instanceof SilentPromptAbortError) {
        opts.onSecretsLockedReject?.(hostId, sid, () => void sendWidgetPrompt(rawText));
        return;
      }
      if (
        !opts.isDisposed() &&
        opts.getHostId() === hostId &&
        opts.getSessionId() === sid
      ) {
        opts.toast(
          error instanceof Error ? error.message : "Could not send message",
          "err",
        );
        opts.t.fetchSession(sid);
      }
    } finally {
      setSending(false);
    }
  }

  return {
    inputPrompt,
    setInputPrompt,
    flushDraft,
    ...attachments,
    clearAttachments,
    sending,
    mentions,
    addContextOpen,
    setAddContextOpen,
    addContextSubView,
    setAddContextSubView,
    slashIndex,
    setSlashIndex,
    slashMatches,
    pickSlash,
    dismissSlash: () => setSlashDismissed(inputPrompt()),
    sendPrompt,
    sendGoalPrompt,
    sendWidgetPrompt,
    notePromptReply,
  };
}

export type Composer = ReturnType<typeof createComposer>;
