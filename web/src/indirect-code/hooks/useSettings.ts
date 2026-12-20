import type { DaemonCommand, DaemonMessage } from "../daemon-protocol";
import {
  batch,
  createEffect,
  createMemo,
  createSignal,
  on,
  onCleanup,
} from "solid-js";
import type { AgentSettings, SkillConfig, SkillFileErrorEntry, SkillTemplateEntry } from "../types";
import type { RcConfig } from "../store/sessions";
import {
  arePermissionRulesEqual,
  normalizeAccessMode,
  normalizeGuardPolicy,
  normalizeMidTurnSend,
  normalizePermissionRules,
  resolveDefaultAccess,
} from "../utils/settingsValidation";

const defaults: AgentSettings = {
  autoCompactPercent: 80,
  noAutoTitle: false,
  defaultAccess: "auto",
  jailByDefault: true,
  sensitiveDaemonReadPolicy: "ask",
  shellPipeToInterpreterPolicy: "ask",
  permissionRules: [],
  insecureTls: false,
  httpProxy: "",
  midTurnSend: "queue",
};

export function validateProxyUrl(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  try {
    const parsed = new URL(trimmed);
    if (!["http:", "https:", "socks5:", "socks5h:"].includes(parsed.protocol)) {
      return "Use http://, https://, or socks5:// for the proxy URL.";
    }
    if (!parsed.hostname) {
      return "Enter a valid proxy host.";
    }
    return null;
  } catch {
    return "Enter a valid URL (for example http://proxy.local:8080).";
  }
}

function areAgentSettingsEqual(a: AgentSettings, b: AgentSettings): boolean {
  return (
    a.autoCompactPercent === b.autoCompactPercent &&
    a.noAutoTitle === b.noAutoTitle &&
    normalizeAccessMode(a.defaultAccess, "auto") ===
      normalizeAccessMode(b.defaultAccess, "auto") &&
    normalizeGuardPolicy(a.sensitiveDaemonReadPolicy, "ask") ===
      normalizeGuardPolicy(b.sensitiveDaemonReadPolicy, "ask") &&
    normalizeGuardPolicy(a.shellPipeToInterpreterPolicy, "ask") ===
      normalizeGuardPolicy(b.shellPipeToInterpreterPolicy, "ask") &&
    arePermissionRulesEqual(a.permissionRules, b.permissionRules) &&
    a.insecureTls === b.insecureTls &&
    a.httpProxy === b.httpProxy &&
    normalizeMidTurnSend(a.midTurnSend) === normalizeMidTurnSend(b.midTurnSend)
  );
}

/** Settings edits are local drafts. Only the daemon mirror feeds the composer. */
export function createSettings(opts: {
  send: (payload: DaemonCommand) => void;
  isOpen: () => boolean;
  isHostOnline: () => boolean;
  getHostId: () => string;
  toast: (message: string, kind?: "ok" | "err") => void;
  getConfigDoc: () => RcConfig | null;
  refreshConfig: () => Promise<void>;
}) {
  const [showConfigModal, setShowConfigModal] = createSignal(false);
  const [daemonSettings, setDaemonSettings] = createSignal<AgentSettings>({
    ...defaults,
  });
  const [savingSettings, setSavingSettings] = createSignal(false);
  const [settingsError, setSettingsError] = createSignal("");
  const [baseRevision, setBaseRevision] = createSignal<string>();
  const [baseSettings, setBaseSettings] = createSignal<AgentSettings>();
  const configDoc = () => {
    const doc = opts.getConfigDoc();
    return doc?.hostId === opts.getHostId() ? doc : null;
  };
  const configLoaded = () => Boolean(configDoc());

  // Skills remain in the config mirror for existing hosts and are consumed by
  // the composer. They are no longer editable through host settings.
  const savedSkills = createMemo<Record<string, SkillConfig>>(
    () => configDoc()?.skills || {},
  );
  /** Whether the daemon's OFFICIAL skill list has been received for this
   * host (config mirror present and skills field populated). */
  const skillsLoaded = () => configDoc()?.skills != null;
  /** Skill files the daemon failed to load (hand-edited modules with a
   * syntax or schema error). The daemon watches its skills directory, so
   * this list — like savedSkills — refreshes on its own after an edit. */
  const skillErrors = createMemo<string[]>(() => configDoc()?.skillErrors ?? []);
  /** Structured per-file load errors for standalone user skill files. */
  const skillFileErrors = createMemo<SkillFileErrorEntry[]>(
    () => configDoc()?.skillFileErrors ?? [],
  );
  /** Base-only (`usable: "never"`) skill templates available for JS imports. */
  const skillTemplates = createMemo<SkillTemplateEntry[]>(
    () => configDoc()?.skillTemplates ?? [],
  );
  function readMirrorSettings(doc: RcConfig | null): AgentSettings {
    const s = doc?.settings || {};
    const defaultAccess = resolveDefaultAccess(s);
    return {
      autoCompactPercent:
        s.autoCompactPercent ??
        s.autoCompactThreshold ??
        s.auto_compact_threshold ??
        80,
      noAutoTitle: s.noAutoTitle ?? s.no_auto_title ?? false,
      defaultAccess,
      jailByDefault: defaultAccess !== "full",
      sensitiveDaemonReadPolicy: normalizeGuardPolicy(
        s.sensitiveDaemonReadPolicy ?? s.sensitive_daemon_read_policy,
        "ask",
      ),
      shellPipeToInterpreterPolicy: normalizeGuardPolicy(
        s.shellPipeToInterpreterPolicy ?? s.shell_pipe_to_interpreter_policy,
        "ask",
      ),
      permissionRules: normalizePermissionRules(
        s.permissionRules ?? s.permission_rules,
      ),
      insecureTls: s.insecureTls ?? s.insecure ?? false,
      httpProxy: s.httpProxy ?? s.http_proxy ?? "",
      midTurnSend: normalizeMidTurnSend(s.midTurnSend ?? s.mid_turn_send),
    };
  }

  const settingsChanged = createMemo(() => {
    if (!showConfigModal() || savingSettings()) return false;
    const doc = configDoc();
    if (!doc) return false;
    const baseRev = baseRevision();
    if (baseRev && doc.revision && baseRev !== doc.revision) return true;
    const baseSnap = baseSettings();
    if (baseSnap && !areAgentSettingsEqual(baseSnap, readMirrorSettings(doc))) {
      return true;
    }
    return false;
  });
  let saveRequest: { id: string; host: string; revision?: string } | undefined;
  let saveTimer: ReturnType<typeof setTimeout> | undefined;
  let hydratedOnOpen = false;

  const settingsDirty = () => {
    if (!configDoc()) return false;
    const cur = daemonSettings();
    const base = readMirrorSettings(configDoc());
    return !areAgentSettingsEqual(cur, base);
  };

  function readMirror() {
    const doc = configDoc();
    const snap = readMirrorSettings(doc);
    batch(() => {
      setDaemonSettings(snap);
      setBaseSettings(snap);
      setBaseRevision(doc?.revision);
    });
  }

  createEffect(() => {
    const open = showConfigModal();
    const doc = configDoc();
    if (!open) {
      hydratedOnOpen = false;
      readMirror();
    } else if (!hydratedOnOpen && doc) {
      hydratedOnOpen = true;
      readMirror();
    }
  });

  function stopPending() {
    clearTimeout(saveTimer);
    saveRequest = undefined;
    setSavingSettings(false);
  }

  createEffect(
    on(
      opts.getHostId,
      () => {
        stopPending();
        setSettingsError("");
        setShowConfigModal(false);
      },
      { defer: true },
    ),
  );
  onCleanup(stopPending);

  function openSettings(sectionId?: string) {
    hydratedOnOpen = Boolean(configDoc());
    readMirror();
    setSettingsError("");
    setShowConfigModal(true);
    if (sectionId && typeof document !== "undefined") {
      const jump = () =>
        document
          .getElementById(sectionId)
          ?.scrollIntoView({ behavior: "smooth", block: "start" });
      if (typeof requestAnimationFrame === "function") requestAnimationFrame(jump);
      else jump();
    }
  }

  function cancelSettings() {
    if (savingSettings()) return;
    stopPending();
    setSettingsError("");
    setShowConfigModal(false);
  }

  function reloadSettings() {
    if (savingSettings()) return;
    const host = opts.getHostId();
    void opts
      .refreshConfig()
      .then(() => {
        if (host !== opts.getHostId()) return;
        readMirror();
        setSettingsError("");
      })
      .catch(() => {
        if (host === opts.getHostId())
          setSettingsError(
            "Could not reload settings. Reconnect the host and try again.",
          );
      });
  }

  function failSave(message: string) {
    clearTimeout(saveTimer);
    saveRequest = undefined;
    setSavingSettings(false);
    setSettingsError(message);
  }

  // A save is complete only after the authoritative config mirror reports the
  // revision returned by the daemon.
  createEffect(() => {
    const revision = configDoc()?.revision;
    if (
      !savingSettings() ||
      !saveRequest?.revision ||
      revision !== saveRequest.revision
    )
      return;
    clearTimeout(saveTimer);
    saveRequest = undefined;
    setSavingSettings(false);
    setShowConfigModal(false);
    opts.toast("Settings saved on the host", "ok");
  });

  function saveDaemonConfig() {
    if (savingSettings()) return false;
    if (!opts.isOpen() || !opts.isHostOnline()) {
      setSettingsError("Reconnect the host before saving settings");
      return false;
    }
    if (!configDoc()) {
      setSettingsError("Wait for host settings to load before saving.");
      return false;
    }
    if (settingsChanged()) {
      setSettingsError(
        "Settings changed on another client. Reload the latest settings before saving.",
      );
      return false;
    }
    const s = daemonSettings();
    const proxyError = validateProxyUrl(s.httpProxy ?? "");
    if (proxyError) {
      setSettingsError(proxyError);
      return false;
    }
    saveRequest = { id: crypto.randomUUID(), host: opts.getHostId() };
    setSettingsError("");
    setSavingSettings(true);
    saveTimer = setTimeout(
      () =>
        failSave(
          "Save confirmation did not arrive. Reload settings to check whether the host saved your changes.",
        ),
      15000,
    );
    const defaultAccess = normalizeAccessMode(s.defaultAccess, "auto");
    opts.send({
      type: "update_config",
      requestId: saveRequest.id,
      expectedRevision: baseRevision(),
      settings: {
        auto_compact_threshold: s.autoCompactPercent,
        no_auto_title: s.noAutoTitle,
        default_access: defaultAccess,
        jail_by_default: defaultAccess !== "full",
        sensitive_daemon_read_policy: normalizeGuardPolicy(
          s.sensitiveDaemonReadPolicy,
          "ask",
        ),
        shell_pipe_to_interpreter_policy: normalizeGuardPolicy(
          s.shellPipeToInterpreterPolicy,
          "ask",
        ),
        permission_rules: normalizePermissionRules(s.permissionRules),
        insecure: s.insecureTls,
        http_proxy: s.httpProxy,
        mid_turn_send: normalizeMidTurnSend(s.midTurnSend),
      },
    });
    return true;
  }

  function handleSettingsMessage(msg: DaemonMessage): boolean {
    if (msg.hostId !== opts.getHostId()) return false;
    if (
      msg.type === "config_updated" &&
      saveRequest &&
      saveRequest.host === opts.getHostId() &&
      saveRequest.id === msg.requestId
    ) {
      if (!msg.success || !msg.revision) {
        failSave(
          msg.error ||
            "The host did not confirm the save. Update the daemon and reload settings.",
        );
        return true;
      }
      saveRequest.revision = msg.revision;
      const id = saveRequest.id;
      void opts
        .refreshConfig()
        .then(() => {
          if (saveRequest?.id !== id) return;
          // The mirror may already have this revision (a no-op save).
          if (configDoc()?.revision === saveRequest.revision) {
            clearTimeout(saveTimer);
            saveRequest = undefined;
            setSavingSettings(false);
            setShowConfigModal(false);
            opts.toast("Settings saved on the host", "ok");
          }
        })
        .catch(() => {
          if (saveRequest?.id === id)
            failSave(
              "Settings were saved, but the refreshed configuration could not be loaded.",
            );
        });
      return true;
    }
    if (
      msg.type === "error" &&
      saveRequest &&
      saveRequest.host === opts.getHostId() &&
      saveRequest.id === msg.requestId
    ) {
      failSave(msg.message || "Settings could not be saved.");
      return true;
    }
    return false;
  }

  return {
    showConfigModal,
    configLoaded,
    savingSettings,
    settingsError,
    settingsChanged,
    settingsDirty,
    daemonSettings,
    setDaemonSettings,
    savedSkills,
    skillsLoaded,
    skillErrors,
    skillFileErrors,
    skillTemplates,
    openSettings,
    cancelSettings,
    reloadSettings,
    saveDaemonConfig,
    handleSettingsMessage,
  };
}

export type Settings = ReturnType<typeof createSettings>;
