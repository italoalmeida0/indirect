import { createEffect, createMemo, createSignal, For, on, Show, untrack } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Button } from "../../../ds/components/button";
import { Alert, Badge, Spinner, Switch } from "../../../ds/components/controls";
import { Dialog } from "../../../ds/components/dialog";
import { Drawer } from "../../../ds/components/overlay";
import { SegmentedControl } from "../../../ds/components/segmented";
import { TabPanel, Tabs } from "../../../ds/components/tabs";
import { press } from "../../../ds/motion/press";
import { useAppsCtx, useHost, useUI } from "../../ctx";
import type {
  AppBackendMode,
  AppCapabilities,
  AppFsAccessMode,
  AppFsPathRule,
  AppRecord,
} from "../../types";
import { InventoryConfirmButton } from "../plugins/Inventory";
import { AppIcon } from "./AppIcon";

function cloneCapabilities(c: AppCapabilities): AppCapabilities {
  return {
    fsMode: c.fsMode,
    fsPaths: c.fsPaths.map((p) => ({ path: p.path, access: p.access })),
    allowAllWebsites: c.allowAllWebsites,
    allowedDomains: [...c.allowedDomains],
    allowLocalNetwork: c.allowLocalNetwork,
    ai: c.ai,
    notifications: c.notifications,
    runCommands: c.runCommands,
    secrets: [...c.secrets],
  };
}

function capabilitiesEqual(a: AppCapabilities, b: AppCapabilities): boolean {
  if (
    a.fsMode !== b.fsMode ||
    a.allowAllWebsites !== b.allowAllWebsites ||
    a.allowLocalNetwork !== b.allowLocalNetwork ||
    a.ai !== b.ai ||
    a.notifications !== b.notifications ||
    a.runCommands !== b.runCommands ||
    a.fsPaths.length !== b.fsPaths.length ||
    a.allowedDomains.length !== b.allowedDomains.length ||
    a.secrets.length !== b.secrets.length
  ) {
    return false;
  }
  for (let i = 0; i < a.fsPaths.length; i++) {
    if (a.fsPaths[i]!.path !== b.fsPaths[i]!.path || a.fsPaths[i]!.access !== b.fsPaths[i]!.access) {
      return false;
    }
  }
  for (let i = 0; i < a.allowedDomains.length; i++) {
    if (a.allowedDomains[i] !== b.allowedDomains[i]) return false;
  }
  for (let i = 0; i < a.secrets.length; i++) {
    if (a.secrets[i] !== b.secrets[i]) return false;
  }
  return true;
}

function formatLogTime(ts: number): string {
  if (!Number.isFinite(ts) || ts <= 0) return "";
  try {
    const d = new Date(ts);
    return d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });
  } catch {
    return "";
  }
}

function runtimeStatusLabel(app: AppRecord): { label: string; tone: "success" | "warning" | "danger" | "info" | "neutral" } {
  if (app.pendingApproval) return { label: "Needs attention", tone: "warning" };
  if (app.phase === "building") return { label: "Building", tone: "info" };
  if (app.phase === "draft") return { label: "Draft", tone: "neutral" };
  switch (app.runtimeStatus) {
    case "running":
      return { label: "Running", tone: "success" };
    case "starting":
      return { label: "Starting", tone: "info" };
    case "sleeping":
      return { label: "Sleeping", tone: "neutral" };
    case "error":
      return { label: "Needs attention", tone: "danger" };
    case "stopped":
      return app.hasBackend ? { label: "Stopped", tone: "neutral" } : { label: "Ready", tone: "neutral" };
    default:
      return { label: "Ready", tone: "neutral" };
  }
}

function humanizeAppLastError(raw: string): string {
  const msg = (raw || "").trim();
  if (!msg) return "This app stopped unexpectedly. Check the logs for details.";
  if (/permission|denied|unauthorized|forbidden/i.test(msg)) {
    return "This app tried to access something that isn't enabled in Permissions.";
  }
  if (/timed?\s*out/i.test(msg)) {
    return "This app stopped responding. Try restarting it or check the logs for details.";
  }
  if (/memory|oom|out of memory|heap/i.test(msg)) {
    return "This app ran out of memory and stopped. Try restarting it.";
  }
  if (
    /quickjs|qjs|exit\s*(code|status)|signal|sigkill|sigterm|rpc|ipc|ndjson|sqlite|daemon|sandbox|runtime|worker|stack|referenceerror|typeerror|syntaxerror|error:|at\s+\S+:\d+|\n/i.test(
      msg,
    ) ||
    msg.length > 140
  ) {
    return "This app stopped unexpectedly. Check the logs for details or try restarting it.";
  }
  return msg;
}

function formatScheduleSummary(s: { cron?: string; intervalMs?: number }): string {
  if (s.cron) return s.cron;
  if (s.intervalMs && s.intervalMs > 0) {
    const mins = Math.round(s.intervalMs / 60_000);
    if (mins < 60) return `Every ${Math.max(1, mins)} min`;
    const hours = Math.round(mins / 60);
    return hours === 1 ? "Every hour" : `Every ${hours} hours`;
  }
  return "Scheduled";
}

export function ClearAppConversationDialog(props: {
  open: boolean;
  app: AppRecord | null;
  onClose: () => void;
}) {
  const apps = useAppsCtx();
  const ui = useUI();
  const [clearing, setClearing] = createSignal(false);

  const handleConfirm = async () => {
    const target = props.app;
    if (!target || clearing()) return;
    setClearing(true);
    try {
      await apps.clearAppSession(target.id);
      props.onClose();
    } catch (err) {
      ui.toast(err instanceof Error ? err.message : "Could not clear conversation.", "err");
    } finally {
      setClearing(false);
    }
  };

  return (
    <Dialog
      open={props.open && Boolean(props.app)}
      onClose={props.onClose}
      title="Clear conversation"
      width="max-w-md"
      footer={
        <div class="flex w-full items-center justify-end gap-2">
          <Button variant="ghost" size="sm" disabled={clearing()} onClick={props.onClose}>
            Cancel
          </Button>
          <Button variant="primary" size="sm" loading={clearing()} onClick={() => void handleConfirm()}>
            Clear conversation
          </Button>
        </div>
      }
    >
      <p class="text-xs sm:text-[13px] text-fg-secondary leading-relaxed">
        Clears only the chat history and context for this app so you can start fresh with the assistant. Your app and all of its saved data stay untouched.
      </p>
    </Dialog>
  );
}

export function AppInspectorDrawer(props: {
  onRequestClearConversation: () => void;
}) {
  const apps = useAppsCtx();
  const h = useHost();
  const ui = useUI();

  const route = () =>
    ui.appsRoute?.() ?? {
      appId: "",
      viewMode: "app" as const,
      inspectorOpen: false,
      inspectorTab: "status" as const,
    };

  const app = createMemo(() => (route().appId ? apps.appById(route().appId) : null));
  // Retain the last displayed app record while the Drawer plays its exit animation
  // so deleting an app never causes a SolidJS "Stale read from <Show>" or empty flash.
  const [renderedApp, setRenderedApp] = createSignal<AppRecord | null>(null);
  createEffect(() => {
    const cur = app();
    if (cur) setRenderedApp(cur);
  });
  const displayApp = createMemo(() => app() ?? renderedApp());
  const open = createMemo(() => Boolean(ui.appsView?.() && route().inspectorOpen && app()));
  const activeTab = () => route().inspectorTab;
  const hostOnline = () => h.activeHost?.()?.status === "online" && h.wsOpen();

  const [draftCaps, setDraftCaps] = createSignal<AppCapabilities>({
    fsMode: "sandbox",
    fsPaths: [],
    allowAllWebsites: false,
    allowedDomains: [],
    allowLocalNetwork: false,
    ai: false,
    notifications: false,
    runCommands: false,
    secrets: [],
  });
  const [newFolderPath, setNewFolderPath] = createSignal("");
  const [newFolderAccess, setNewFolderAccess] = createSignal<"read" | "read-write">("read");
  const [newDomain, setNewDomain] = createSignal("");
  const [newSecretName, setNewSecretName] = createSignal("");
  const [savingPerms, setSavingPerms] = createSignal(false);

  // Sync draft permissions strictly when drawer opens, switches app, or approval state changes.
  createEffect(
    on(
      () => [open(), app()?.id, app()?.pendingApproval] as const,
      ([isOpen]) => {
        const current = untrack(app);
        if (!isOpen || !current) return;
        const source =
          current.pendingApproval && current.requestedCapabilities
            ? current.requestedCapabilities
            : current.capabilities;
        setDraftCaps(cloneCapabilities(source));
        setNewFolderPath("");
        setNewDomain("");
        setNewSecretName("");
      },
    ),
  );

  // Fetch logs strictly when opening or switching onto the Logs tab while online.
  createEffect(
    on(
      () => [open(), app()?.id, activeTab() === "logs", hostOnline()] as const,
      ([isOpen, appId, onLogsTab, online]) => {
        if (!isOpen || !appId || !onLogsTab || !online) return;
        void apps.fetchLogs(appId, { tail: 200 }).catch(() => {});
      },
    ),
  );

  const permissionsDirty = createMemo(() => {
    const current = app();
    if (!current) return false;
    return Boolean(current.pendingApproval) || !capabilitiesEqual(draftCaps(), current.capabilities);
  });

  const closeDrawer = () => {
    ui.setAppsRoute?.((prev) => ({ ...prev, inspectorOpen: false }));
  };

  const setTab = (next: "status" | "permissions" | "logs") => {
    ui.setAppsRoute?.((prev) => ({ ...prev, inspectorTab: next }));
  };

  const updateDraft = (fn: (cur: AppCapabilities) => AppCapabilities) => {
    setDraftCaps((cur) => fn(cloneCapabilities(cur)));
  };

  const addFolderRule = () => {
    const path = newFolderPath().trim();
    if (!path) return;
    updateDraft((c) => {
      if (c.fsPaths.some((r) => r.path === path)) return c;
      c.fsPaths.push({ path, access: newFolderAccess() });
      return c;
    });
    setNewFolderPath("");
  };

  const removeFolderRule = (index: number) => {
    updateDraft((c) => {
      c.fsPaths.splice(index, 1);
      return c;
    });
  };

  const toggleFolderAccess = (index: number) => {
    updateDraft((c) => {
      const rule = c.fsPaths[index];
      if (rule) rule.access = rule.access === "read-write" ? "read" : "read-write";
      return c;
    });
  };

  const addDomain = () => {
    const cleaned = newDomain()
      .trim()
      .replace(/^https?:\/\//i, "")
      .replace(/\/.*$/, "")
      .toLowerCase();
    if (!cleaned) return;
    updateDraft((c) => {
      if (!c.allowedDomains.includes(cleaned)) c.allowedDomains.push(cleaned);
      return c;
    });
    setNewDomain("");
  };

  const removeDomain = (domain: string) => {
    updateDraft((c) => {
      c.allowedDomains = c.allowedDomains.filter((d) => d !== domain);
      return c;
    });
  };

  const addSecret = () => {
    const name = newSecretName().trim();
    if (!name) return;
    updateDraft((c) => {
      if (!c.secrets.includes(name)) c.secrets.push(name);
      return c;
    });
    setNewSecretName("");
  };

  const removeSecret = (name: string) => {
    updateDraft((c) => {
      c.secrets = c.secrets.filter((s) => s !== name);
      return c;
    });
  };

  const savePermissions = async (approvePending = false) => {
    const current = app();
    if (!current || savingPerms()) return;
    setSavingPerms(true);
    try {
      await apps.updateSettings(current.id, {
        capabilities: draftCaps(),
        ...(approvePending || current.pendingApproval ? { approvePending: true } : {}),
      });
      ui.toast(
        approvePending || current.pendingApproval
          ? "Permissions approved and saved"
          : "Permissions saved",
        "ok",
      );
    } catch (err) {
      ui.toast(err instanceof Error ? err.message : "Could not save permissions.", "err");
    } finally {
      setSavingPerms(false);
    }
  };

  const handleBackendMode = async (mode: AppBackendMode) => {
    const current = app();
    if (!current || !hostOnline()) return;
    try {
      await apps.updateSettings(current.id, { backendMode: mode });
      ui.toast(
        mode === "always-on"
          ? "App will stay running in the background"
          : "App will start when opened",
        "ok",
      );
    } catch (err) {
      ui.toast(err instanceof Error ? err.message : "Could not update startup mode.", "err");
    }
  };

  const runRuntimeAction = async (action: "start" | "stop" | "restart") => {
    const current = app();
    if (!current || !hostOnline()) return;
    try {
      if (action === "start") await apps.startApp(current.id);
      else if (action === "stop") await apps.stopApp(current.id);
      else await apps.restartApp(current.id);
    } catch (err) {
      ui.toast(err instanceof Error ? err.message : "Could not update app state.", "err");
    }
  };

  return (
    <Drawer
      open={open()}
      onClose={closeDrawer}
      side="right"
      label={`${displayApp()?.name || "App"} settings`}
      class="rc-inspector rc-app-inspector !w-full sm:!w-[26rem] lg:!w-[28rem]"
    >
      <Show when={Boolean(displayApp())}>
        {(() => {
          const currentApp = () => displayApp()!;
          const status = () => runtimeStatusLabel(currentApp());
          const busy = () => apps.isAppBusy(currentApp().id);
          const isRunning = () =>
            currentApp().runtimeStatus === "running" ||
            currentApp().runtimeStatus === "starting";
          const logs = () => apps.logsFor(currentApp().id);
          const loadingLogs = () => apps.logsLoading(currentApp().id);

          return (
            <div class="flex h-full min-h-0 flex-col">
              <div class="rc-inspector-heading flex items-start justify-between gap-3">
                <div class="flex items-center gap-3 min-w-0">
                  <AppIcon app={currentApp()} size="md" />
                  <div class="min-w-0">
                    <h2 class="text-sm font-medium text-fg truncate">
                      {currentApp().name || "Untitled app"}
                    </h2>
                    <Show when={currentApp().description}>
                      <p class="mt-0.5 text-xs text-fg-secondary line-clamp-2">
                        {currentApp().description}
                      </p>
                    </Show>
                  </div>
                </div>
                <button
                  type="button"
                  ref={press}
                  onClick={closeDrawer}
                  aria-label="Close settings"
                  class="ui-icon-button h-7 w-7 shrink-0 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg"
                >
                  <Iconify icon="iconoven:close" size={14} />
                </button>
              </div>

              <div class="rc-inspector-tabs shrink-0">
                <Tabs
                  id="rc-app-inspector-tabs"
                  variant="line"
                  label="App settings sections"
                  value={activeTab()}
                  onChange={setTab}
                  items={[
                    { value: "status" as const, label: "Status" },
                    {
                      value: "permissions" as const,
                      label: (
                        <span class="inline-flex items-center gap-1.5">
                          <span>Permissions</span>
                          <Show when={currentApp().pendingApproval}>
                            <span class="size-1.5 rounded-full bg-warning" aria-hidden="true" />
                          </Show>
                        </span>
                      ),
                    },
                    { value: "logs" as const, label: "Logs" },
                  ]}
                />
              </div>

              <div class={`rc-inspector-body space-y-3 ${activeTab() === "permissions" ? "!pb-0" : ""}`}>
                {/* STATUS TAB */}
                <TabPanel id="rc-app-inspector-tabs" value="status" active={activeTab()} class="space-y-3">
                  <div class="rounded-lg border border-border bg-surface p-3 space-y-2.5">
                    <div class="flex items-center justify-between gap-2.5">
                      <span class="text-xs text-fg-muted">Current state</span>
                      <Badge size="sm" dot tone={status().tone}>
                        {status().label}
                      </Badge>
                    </div>

                    <Show when={Boolean(currentApp().lastError)}>
                      <Alert
                        tone="danger"
                        title="App encountered an issue"
                        action={
                          <Button
                            variant="secondary"
                            size="xs"
                            onClick={() => setTab("logs")}
                          >
                            View logs
                          </Button>
                        }
                      >
                        <span class="text-xs">{humanizeAppLastError(currentApp().lastError ?? "")}</span>
                      </Alert>
                    </Show>

                    <Show when={currentApp().hasBackend}>
                      <div class="flex flex-wrap items-center gap-2 pt-1 border-t border-border-subtle">
                        <Show
                          when={isRunning()}
                          fallback={
                            <Button
                              variant="primary"
                              size="xs"
                              disabled={!hostOnline() || busy()}
                              onClick={() => void runRuntimeAction("start")}
                            >
                              <Iconify icon="iconoven:play" size={12} />
                              <span>Start</span>
                            </Button>
                          }
                        >
                          <Button
                            variant="secondary"
                            size="xs"
                            disabled={!hostOnline() || busy()}
                            onClick={() => void runRuntimeAction("stop")}
                          >
                            <Iconify icon="iconoven:stop-circle" size={12} />
                            <span>Stop</span>
                          </Button>
                        </Show>
                        <Button
                          variant="secondary"
                          size="xs"
                          disabled={!hostOnline() || busy()}
                          onClick={() => void runRuntimeAction("restart")}
                        >
                          <Iconify icon="iconoven:refresh" size={12} />
                          <span>Restart</span>
                        </Button>
                      </div>
                    </Show>
                  </div>

                  <Show when={currentApp().hasBackend}>
                    <div class="rounded-lg border border-border bg-surface p-3 space-y-2">
                      <div class="space-y-0.5">
                        <h3 class="text-xs font-medium text-fg">Startup mode</h3>
                        <p class="text-2xs text-fg-muted">
                          Choose whether this app runs only while open or stays active in the background.
                        </p>
                      </div>
                      <SegmentedControl
                        size="sm"
                        label="Startup mode"
                        class="rc-segmented-fill"
                        value={
                          currentApp().backendMode === "always-on"
                            ? "always-on"
                            : "on-demand"
                        }
                        onChange={(next) => void handleBackendMode(next)}
                        options={[
                          {
                            value: "on-demand" as const,
                            label: "Start when opened",
                            disabled: !hostOnline() || busy(),
                          },
                          {
                            value: "always-on" as const,
                            label: "Keep in background",
                            disabled: !hostOnline() || busy(),
                          },
                        ]}
                      />
                    </div>
                  </Show>

                  <Show when={currentApp().schedules.length > 0}>
                    <div class="rounded-lg border border-border bg-surface overflow-hidden">
                      <div class="rc-section-strip px-3 py-1.5 border-b border-border-subtle flex items-center justify-between">
                        <span class="text-2xs font-medium text-fg-muted">Scheduled tasks</span>
                        <span class="text-2xs text-fg-muted tabular-nums">
                          {currentApp().schedules.length}
                        </span>
                      </div>
                      <div class="divide-y divide-border-subtle">
                        <For each={currentApp().schedules}>
                          {(sched) => (
                            <div class="px-3 py-2 flex items-center justify-between gap-2.5">
                              <div class="min-w-0">
                                <p class="text-xs font-medium text-fg truncate">
                                  {sched.name || sched.description || "Scheduled task"}
                                </p>
                                <p class="text-2xs text-fg-muted font-mono">
                                  {formatScheduleSummary(sched)}
                                </p>
                              </div>
                              <Badge size="sm" tone={sched.enabled !== false ? "success" : "neutral"}>
                                {sched.enabled !== false ? "Active" : "Paused"}
                              </Badge>
                            </div>
                          )}
                        </For>
                      </div>
                    </div>
                  </Show>

                  <div class="rounded-lg border border-border-subtle bg-surface-subtle/60 px-3 py-2 flex items-center gap-2">
                    <Iconify icon="iconoven:shield-check" size={14} class="text-success shrink-0" />
                    <p class="text-2xs text-fg-secondary leading-snug">
                      Private to your account on this PC. Never shared via public links.
                    </p>
                  </div>

                  <div class="rounded-lg border border-border bg-surface overflow-hidden">
                    <div class="rc-section-strip px-3 py-1.5 border-b border-border-subtle">
                      <span class="text-2xs font-medium text-fg-muted">App management</span>
                    </div>
                    <div class="divide-y divide-border-subtle">
                      <div class="rc-inventory-row px-3 py-2.5 flex items-center justify-between gap-2.5">
                        <div class="min-w-0">
                          <p class="text-xs font-medium text-fg">Clear conversation</p>
                          <p class="text-2xs text-fg-muted leading-snug">
                            Fresh assistant chat; app and data stay untouched.
                          </p>
                        </div>
                        <div class="rc-inventory-actions flex shrink-0 items-center">
                          <Button
                            variant="secondary"
                            size="xs"
                            disabled={!hostOnline() || busy()}
                            onClick={props.onRequestClearConversation}
                          >
                            Clear
                          </Button>
                        </div>
                      </div>

                      <Show when={currentApp().hasSnapshot}>
                        <div class="rc-inventory-row px-3 py-2.5 flex items-center justify-between gap-2.5">
                          <div class="min-w-0">
                            <p class="text-xs font-medium text-fg">Restore previous version</p>
                            <p class="text-2xs text-fg-muted leading-snug">
                              Revert to the last working version before recent edits.
                            </p>
                          </div>
                          <div class="rc-inventory-actions flex shrink-0 items-center">
                            <InventoryConfirmButton
                              label="Restore"
                              icon="iconoven:rotate-ccw"
                              question="Restore previous version?"
                              confirmLabel="Restore"
                              disabled={!hostOnline() || busy()}
                              onConfirm={async () => {
                                try {
                                  await apps.rollbackApp(currentApp().id);
                                } catch (err) {
                                  ui.toast(
                                    err instanceof Error ? err.message : "Could not restore version.",
                                    "err",
                                  );
                                  throw err;
                                }
                              }}
                            />
                          </div>
                        </div>
                      </Show>

                      <div class="rc-inventory-row px-3 py-2.5 flex items-center justify-between gap-2.5">
                        <div class="min-w-0">
                          <p class="text-xs font-medium text-fg">Reset app data</p>
                          <p class="text-2xs text-fg-muted leading-snug">
                            Erase saved items and settings stored inside this app.
                          </p>
                        </div>
                        <div class="rc-inventory-actions flex shrink-0 items-center">
                          <InventoryConfirmButton
                            label="Reset"
                            icon="iconoven:eraser"
                            question="Erase saved data?"
                            confirmLabel="Reset"
                            disabled={!hostOnline() || busy()}
                            onConfirm={async () => {
                              try {
                                await apps.resetAppData(currentApp().id);
                              } catch (err) {
                                ui.toast(
                                  err instanceof Error ? err.message : "Could not reset app data.",
                                  "err",
                                );
                                throw err;
                              }
                            }}
                          />
                        </div>
                      </div>

                      <div class="rc-inventory-row px-3 py-2.5 flex items-center justify-between gap-2.5">
                        <div class="min-w-0">
                          <p class="text-xs font-medium text-fg">Delete app</p>
                          <p class="text-2xs text-fg-muted leading-snug">
                            Remove this app, its data, and its conversation.
                          </p>
                        </div>
                        <div class="rc-inventory-actions flex shrink-0 items-center">
                          <InventoryConfirmButton
                            label="Delete"
                            icon="iconoven:trash"
                            question="Delete permanently?"
                            confirmLabel="Delete"
                            disabled={!hostOnline() || busy()}
                            onConfirm={async () => {
                              const id = currentApp().id;
                              try {
                                await apps.deleteApp(id);
                                ui.openAppsView?.({
                                  appId: "",
                                  viewMode: "app",
                                  inspectorOpen: false,
                                  inspectorTab: "status",
                                  draftNew: false,
                                });
                              } catch (err) {
                                ui.toast(
                                  err instanceof Error ? err.message : "Could not delete app.",
                                  "err",
                                );
                                throw err;
                              }
                            }}
                          />
                        </div>
                      </div>
                    </div>
                  </div>
                </TabPanel>

                {/* PERMISSIONS TAB */}
                <TabPanel id="rc-app-inspector-tabs" value="permissions" active={activeTab()} class="space-y-3">
                  <Show when={currentApp().pendingApproval}>
                    <Alert
                      tone="warning"
                      title="Permission approval requested"
                      action={
                        <Button
                          variant="primary"
                          size="xs"
                          loading={savingPerms()}
                          disabled={!hostOnline()}
                          onClick={() => void savePermissions(true)}
                        >
                          Approve requested access
                        </Button>
                      }
                    >
                      <span class="text-xs">
                        Review the permissions below, then approve to continue.
                      </span>
                    </Alert>
                  </Show>

                  {/* PC Files */}
                  <div class="rounded-lg border border-border bg-surface p-3 space-y-2.5">
                    <div class="space-y-0.5">
                      <h3 class="text-xs font-medium text-fg">PC files</h3>
                      <p class="text-2xs text-fg-muted">
                        Choose which folders on your PC this app can access.
                      </p>
                    </div>
                    <SegmentedControl
                      size="sm"
                      label="PC file access"
                      class="rc-segmented-fill"
                      value={draftCaps().fsMode}
                      onChange={(next: AppFsAccessMode) =>
                        updateDraft((c) => {
                          c.fsMode = next;
                          return c;
                        })
                      }
                      options={[
                        { value: "sandbox" as const, label: "App folder only" },
                        { value: "folders" as const, label: "Selected folders" },
                        { value: "full-pc" as const, label: "Full PC access" },
                      ]}
                    />

                    <Show when={draftCaps().fsMode === "folders"}>
                      <div class="space-y-2 pt-1">
                        <For each={draftCaps().fsPaths}>
                          {(rule: AppFsPathRule, idx) => (
                            <div class="flex items-center gap-2 rounded-lg border border-border-subtle bg-surface-subtle px-2.5 py-1.5">
                              <Iconify icon="iconoven:folder" size={13} class="text-fg-muted shrink-0" />
                              <span class="min-w-0 flex-1 truncate font-mono text-2xs text-fg">
                                {rule.path}
                              </span>
                              <button
                                type="button"
                                onClick={() => toggleFolderAccess(idx())}
                                class="rounded-md border border-border bg-surface px-2 py-0.5 text-2xs text-fg-secondary hover:text-fg transition-colors cursor-pointer shrink-0"
                              >
                                {rule.access === "read-write" ? "Read & write" : "Read only"}
                              </button>
                              <button
                                type="button"
                                onClick={() => removeFolderRule(idx())}
                                aria-label={`Remove ${rule.path}`}
                                class="ui-icon-button ui-icon-button-xs text-fg-muted hover:text-danger"
                              >
                                <Iconify icon="iconoven:close" size={12} />
                              </button>
                            </div>
                          )}
                        </For>

                        <div class="flex flex-wrap items-center gap-1.5">
                          <input
                            type="text"
                            aria-label="Folder path"
                            value={newFolderPath()}
                            onInput={(e) => setNewFolderPath(e.currentTarget.value)}
                            onKeyDown={(e) => {
                              if (e.key === "Enter") {
                                e.preventDefault();
                                addFolderRule();
                              }
                            }}
                            placeholder="~/Documents"
                            class="h-8 min-w-[10rem] flex-1 rounded-lg border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                          />
                          <button
                            type="button"
                            onClick={() =>
                              setNewFolderAccess((cur) => (cur === "read" ? "read-write" : "read"))
                            }
                            class="h-8 rounded-lg border border-border bg-surface-subtle px-2.5 text-2xs text-fg-secondary hover:text-fg transition-colors cursor-pointer shrink-0"
                          >
                            {newFolderAccess() === "read-write" ? "Read & write" : "Read only"}
                          </button>
                          <Button
                            variant="secondary"
                            size="xs"
                            disabled={!newFolderPath().trim()}
                            onClick={addFolderRule}
                          >
                            Add folder
                          </Button>
                        </div>
                      </div>
                    </Show>

                    <Show when={draftCaps().fsMode === "full-pc"}>
                      <p class="rounded-lg border border-border-subtle bg-surface-subtle px-3 py-2 text-2xs text-fg-secondary leading-relaxed">
                        This app can read and write files anywhere on your PC. Your saved secrets and Indirect settings remain protected.
                      </p>
                    </Show>
                  </div>

                  {/* Internet access */}
                  <div class="rounded-lg border border-border bg-surface p-3 space-y-2.5">
                    <h3 class="text-xs font-medium text-fg">Internet access</h3>

                    <div class="flex items-center justify-between gap-3">
                      <div class="min-w-0">
                        <p class="text-xs text-fg">Allow all websites</p>
                        <p class="text-2xs text-fg-muted">
                          Let this app fetch information from any public website.
                        </p>
                      </div>
                      <Switch
                        checked={draftCaps().allowAllWebsites}
                        ariaLabel="Allow all websites"
                        onChange={(checked) =>
                          updateDraft((c) => {
                            c.allowAllWebsites = checked;
                            return c;
                          })
                        }
                      />
                    </div>

                    <Show when={!draftCaps().allowAllWebsites}>
                      <div class="space-y-2 pt-1 border-t border-border-subtle">
                        <p class="text-2xs text-fg-muted">Allowed websites</p>
                        <Show when={draftCaps().allowedDomains.length > 0}>
                          <div class="flex flex-wrap gap-1.5">
                            <For each={draftCaps().allowedDomains}>
                              {(domain) => (
                                <span class="inline-flex items-center gap-1 rounded-pill border border-border bg-surface-subtle pl-2.5 pr-1 py-0.5 text-2xs text-fg-secondary font-mono">
                                  <span>{domain}</span>
                                  <button
                                    type="button"
                                    onClick={() => removeDomain(domain)}
                                    aria-label={`Remove ${domain}`}
                                    class="inline-flex size-4 items-center justify-center rounded-full text-fg-muted hover:bg-surface-muted hover:text-fg cursor-pointer"
                                  >
                                    <Iconify icon="iconoven:close" size={10} />
                                  </button>
                                </span>
                              )}
                            </For>
                          </div>
                        </Show>
                        <div class="flex items-center gap-1.5">
                          <input
                            type="text"
                            aria-label="Add website"
                            value={newDomain()}
                            onInput={(e) => setNewDomain(e.currentTarget.value)}
                            onKeyDown={(e) => {
                              if (e.key === "Enter") {
                                e.preventDefault();
                                addDomain();
                              }
                            }}
                            placeholder="example.com"
                            class="h-8 min-w-0 flex-1 rounded-lg border border-border-strong bg-surface px-2.5 text-xs text-fg placeholder:text-fg-muted focus:border-accent focus:outline-none"
                          />
                          <Button
                            variant="secondary"
                            size="xs"
                            disabled={!newDomain().trim()}
                            onClick={addDomain}
                          >
                            Add website
                          </Button>
                        </div>
                      </div>
                    </Show>

                    <div class="flex items-center justify-between gap-3 pt-2 border-t border-border-subtle">
                      <div class="min-w-0">
                        <p class="text-xs text-fg">Allow local network</p>
                        <p class="text-2xs text-fg-muted">
                          Connect to devices and services on your home or office network.
                        </p>
                      </div>
                      <Switch
                        checked={draftCaps().allowLocalNetwork}
                        ariaLabel="Allow local network"
                        onChange={(checked) =>
                          updateDraft((c) => {
                            c.allowLocalNetwork = checked;
                            return c;
                          })
                        }
                      />
                    </div>
                  </div>

                  {/* Features */}
                  <div class="rounded-lg border border-border bg-surface p-3 space-y-2.5">
                    <h3 class="text-xs font-medium text-fg">Features</h3>

                    <div class="flex items-center justify-between gap-3">
                      <div class="min-w-0">
                        <p class="text-xs text-fg">Built-in AI</p>
                        <p class="text-2xs text-fg-muted">
                          Use your configured AI models directly inside this app.
                        </p>
                      </div>
                      <Switch
                        checked={draftCaps().ai}
                        ariaLabel="Built-in AI"
                        onChange={(checked) =>
                          updateDraft((c) => {
                            c.ai = checked;
                            return c;
                          })
                        }
                      />
                    </div>

                    <div class="flex items-center justify-between gap-3 pt-2 border-t border-border-subtle">
                      <div class="min-w-0">
                        <p class="text-xs text-fg">Notifications</p>
                        <p class="text-2xs text-fg-muted">
                          Show alerts and reminders from this app.
                        </p>
                      </div>
                      <Switch
                        checked={draftCaps().notifications}
                        ariaLabel="Notifications"
                        onChange={(checked) =>
                          updateDraft((c) => {
                            c.notifications = checked;
                            return c;
                          })
                        }
                      />
                    </div>

                    <div class="flex items-center justify-between gap-3 pt-2 border-t border-border-subtle">
                      <div class="min-w-0">
                        <p class="text-xs text-fg">Run commands</p>
                        <p class="text-2xs text-fg-muted">
                          Allow this app to run local tools on your PC.
                        </p>
                      </div>
                      <Switch
                        checked={draftCaps().runCommands}
                        ariaLabel="Run commands"
                        onChange={(checked) =>
                          updateDraft((c) => {
                            c.runCommands = checked;
                            return c;
                          })
                        }
                      />
                    </div>

                    <div class="space-y-2 pt-2 border-t border-border-subtle">
                      <div>
                        <p class="text-xs text-fg">Saved secrets</p>
                        <p class="text-2xs text-fg-muted">
                          Choose which saved secret names this app can use.
                        </p>
                      </div>
                      <Show when={draftCaps().secrets.length > 0}>
                        <div class="flex flex-wrap gap-1.5">
                          <For each={draftCaps().secrets}>
                            {(sec) => (
                              <span class="inline-flex items-center gap-1 rounded-pill border border-border bg-surface-subtle pl-2.5 pr-1 py-0.5 text-2xs text-fg-secondary font-mono">
                                <span>{sec}</span>
                                <button
                                  type="button"
                                  onClick={() => removeSecret(sec)}
                                  aria-label={`Remove ${sec}`}
                                  class="inline-flex size-4 items-center justify-center rounded-full text-fg-muted hover:bg-surface-muted hover:text-fg cursor-pointer"
                                >
                                  <Iconify icon="iconoven:close" size={10} />
                                </button>
                              </span>
                            )}
                          </For>
                        </div>
                      </Show>
                      <div class="flex items-center gap-1.5">
                        <input
                          type="text"
                          aria-label="Add secret name"
                          value={newSecretName()}
                          onInput={(e) => setNewSecretName(e.currentTarget.value)}
                          onKeyDown={(e) => {
                            if (e.key === "Enter") {
                              e.preventDefault();
                              addSecret();
                            }
                          }}
                          placeholder="API_KEY"
                          class="h-8 min-w-0 flex-1 rounded-lg border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                        />
                        <Button
                          variant="secondary"
                          size="xs"
                          disabled={!newSecretName().trim()}
                          onClick={addSecret}
                        >
                          Add secret
                        </Button>
                      </div>
                    </div>
                  </div>

                  <div class="sticky bottom-0 z-10 -mx-4 px-4 pt-3 pb-4 border-t border-border-subtle bg-background flex items-center justify-end gap-2">
                    <Button
                      variant="primary"
                      size="sm"
                      loading={savingPerms()}
                      disabled={!hostOnline() || !permissionsDirty()}
                      onClick={() => void savePermissions(Boolean(currentApp().pendingApproval))}
                    >
                      {currentApp().pendingApproval ? "Approve & save" : "Save permissions"}
                    </Button>
                  </div>
                </TabPanel>

                {/* LOGS TAB */}
                <TabPanel id="rc-app-inspector-tabs" value="logs" active={activeTab()} class="space-y-3">
                  <div class="flex items-center justify-between gap-2">
                    <span class="text-2xs text-fg-muted">Recent app activity</span>
                    <div class="flex items-center gap-1.5">
                      <Button
                        variant="secondary"
                        size="xs"
                        disabled={!hostOnline() || loadingLogs()}
                        onClick={() => void apps.fetchLogs(currentApp().id, { tail: 200 })}
                      >
                        <Iconify
                          icon="iconoven:refresh"
                          size={12}
                          class={loadingLogs() ? "animate-spin" : ""}
                        />
                        <span>Refresh</span>
                      </Button>
                      <Button
                        variant="ghost"
                        size="xs"
                        disabled={!hostOnline() || loadingLogs() || logs().length === 0}
                        onClick={() => void apps.fetchLogs(currentApp().id, { clear: true })}
                      >
                        Clear
                      </Button>
                    </div>
                  </div>

                  <div class="rounded-xl border border-border bg-surface overflow-hidden">
                    <Show
                      when={!loadingLogs() || logs().length > 0}
                      fallback={
                        <div class="flex items-center justify-center gap-2 py-12 text-xs text-fg-muted">
                          <Spinner class="w-3.5 h-3.5 text-accent" />
                          <span>Loading logs...</span>
                        </div>
                      }
                    >
                      <Show
                        when={logs().length > 0}
                        fallback={
                          <div class="py-12 px-4 text-center space-y-1">
                            <p class="text-xs font-medium text-fg">No activity logs yet</p>
                            <p class="text-2xs text-fg-muted">
                              Messages and app activity will appear here when this app runs.
                            </p>
                          </div>
                        }
                      >
                        <div class="max-h-[60dvh] overflow-y-auto p-3 font-mono text-2xs leading-relaxed space-y-1 select-text">
                          <For each={logs()}>
                            {(line) => (
                              <div class="flex items-start gap-2 break-words">
                                <span class="shrink-0 text-fg-muted tabular-nums">
                                  {formatLogTime(line.ts)}
                                </span>
                                <span
                                  class={
                                    line.level === "error"
                                      ? "text-danger"
                                      : line.level === "warn"
                                        ? "text-warning"
                                        : line.level === "debug"
                                          ? "text-fg-muted"
                                          : "text-fg-secondary"
                                  }
                                >
                                  {line.message}
                                </span>
                              </div>
                            )}
                          </For>
                        </div>
                      </Show>
                    </Show>
                  </div>
                </TabPanel>
              </div>
            </div>
          );
        })()}
      </Show>
    </Drawer>
  );
}
