import {
  createEffect,
  createMemo,
  createSignal,
  For,
  Show,
  untrack,
} from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Button } from "../../../ds/components/button";
import { Progress, Spinner } from "../../../ds/components/controls";
import { SegmentedControl } from "../../../ds/components/segmented";
import { press } from "../../../ds/motion/press";
import {
  useAppsCtx,
  useComposerCtx,
  useHost,
  useSession,
  useTranscriptCtx,
  useUI,
} from "../../ctx";
import type {
  AppBuildStageId,
  AppCategory,
  AppFsAccessMode,
  AppFsPathRule,
  AppRecord,
} from "../../types";
import type { EffortLevel } from "../../utils/effortSpec";
import { formatEffort } from "../../utils/format";
import { ApprovalCard } from "../ApprovalCard";
import { EffortPickerBody } from "../EffortPickerBody";
import { FloatMenu } from "../FloatMenu";
import { RadialSpokeSpinner } from "../LiveIndicators";
import { ModelPickerBody } from "../ModelPickerBody";
import { QuestionPanel, type PendingQuestion } from "../QuestionModal";
import { AppIcon } from "./AppIcon";
import { AppRuntimeFrame } from "./AppRuntimeFrame";

const DRAFT_STARTERS: Array<{
  label: string;
  icon: string;
  fsMode: AppFsAccessMode;
  category: AppCategory;
  prompt: string;
}> = [
  {
    label: "Game guide & tracker",
    icon: "iconoven:gamepad",
    fsMode: "sandbox",
    category: "games",
    prompt:
      "Build a game guide and progress tracker with quest checklists, character builds, and saved progress.",
  },
  {
    label: "PC file organizer",
    icon: "iconoven:folder-open",
    fsMode: "folders",
    category: "utilities",
    prompt:
      "Build a PC file organizer that inspects chosen folders, groups files by type and size, and lets me review cleanup actions safely.",
  },
  {
    label: "Personal dashboard",
    icon: "iconoven:layout-dashboard",
    fsMode: "sandbox",
    category: "dashboards",
    prompt:
      "Build a personal daily dashboard with priorities, habit tracking, quick notes, and a focus timer.",
  },
  {
    label: "Daily study studio",
    icon: "iconoven:graduation-cap",
    fsMode: "sandbox",
    category: "ai",
    prompt:
      "Build a daily study studio with flashcard decks, spaced-repetition review, and AI practice quizzes.",
  },
];

const BUILD_STEPS: Array<{ id: Exclude<AppBuildStageId, "ready">; label: string; defaultNote: string }> = [
  {
    id: "manifest",
    label: "Setting up",
    defaultNote: "Defining your app structure, icon, and permissions...",
  },
  {
    id: "backend",
    label: "Logic & data",
    defaultNote: "Creating data storage and interactive features...",
  },
  {
    id: "frontend",
    label: "Interface",
    defaultNote: "Designing screens, layouts, and controls...",
  },
  {
    id: "verify",
    label: "Launching",
    defaultNote: "Checking everything so your app launches smoothly...",
  },
];

const JARGON_PATTERN =
  /\b(?:manifest|slot|app_stage|app_manifest_set|app_backend_test|app_frontend_lint|app_deploy|app_server_logs|app_backend_set|app_frontend_set|sqlite|ipc|ndjson|obscura|sucrase|supervisor|quickjs|qjs|rpc|sse|daemon|sandbox|runtime|btdby4|gen-ui|unish|db\.bt4|ast|iframe|worker)\b/i;

function stageOrder(stage?: AppBuildStageId): number {
  switch (stage) {
    case "manifest":
      return 0;
    case "backend":
      return 1;
    case "frontend":
      return 2;
    case "verify":
      return 3;
    case "ready":
      return 4;
    default:
      return 0;
  }
}

function humanizeBuildUpdate(app: AppRecord): string {
  const raw = app.buildProgress?.label?.trim() || "";
  if (raw && !JARGON_PATTERN.test(raw)) {
    return raw;
  }
  const idx = Math.min(BUILD_STEPS.length - 1, stageOrder(app.buildProgress?.stage));
  return BUILD_STEPS[idx]?.defaultNote ?? "Working on your app...";
}

function progressPercentFor(app: AppRecord): number {
  const explicit = app.buildProgress?.percent;
  if (typeof explicit === "number" && Number.isFinite(explicit)) {
    return Math.max(8, Math.min(100, Math.round(explicit)));
  }
  switch (app.buildProgress?.stage) {
    case "manifest":
      return 18;
    case "backend":
      return 45;
    case "frontend":
      return 72;
    case "verify":
      return 92;
    case "ready":
      return 100;
    default:
      return 14;
  }
}

function summarizeRequestedAccess(app: AppRecord): string[] {
  const req = app.requestedCapabilities;
  if (!req) return ["Additional permissions requested by this app."];
  const notes: string[] = [];
  if (req.fsMode === "full-pc") notes.push("Full PC access to read and organize files");
  else if (req.fsMode === "folders" && req.fsPaths.length > 0) {
    notes.push(`Access to ${req.fsPaths.length} selected ${req.fsPaths.length === 1 ? "folder" : "folders"}`);
  }
  if (req.allowAllWebsites) notes.push("Access to fetch information from websites");
  else if (req.allowedDomains.length > 0) {
    notes.push(`Access to ${req.allowedDomains.slice(0, 2).join(", ")}${req.allowedDomains.length > 2 ? " and more" : ""}`);
  }
  if (req.allowLocalNetwork) notes.push("Local network access");
  if (req.ai) notes.push("Built-in AI features");
  if (req.notifications) notes.push("Notifications");
  if (req.runCommands) notes.push("Run local commands");
  if (req.secrets.length > 0) notes.push(`Saved secrets (${req.secrets.join(", ")})`);
  return notes.length > 0 ? notes : ["Updated app permissions"];
}

export function AppWorkspaceView(props: {
  app: AppRecord | null;
  draftSeed?: { nonce: number; prompt: string; fsMode: AppFsAccessMode; category?: AppCategory };
  fullscreen: boolean;
  onExitFullscreen: () => void;
}) {
  const apps = useAppsCtx();
  const h = useHost();
  const s = useSession();
  const t = useTranscriptCtx();
  const c = useComposerCtx();
  const ui = useUI();

  // Draft studio state
  const [draftPrompt, setDraftPrompt] = createSignal("");
  const [draftFsMode, setDraftFsMode] = createSignal<AppFsAccessMode>("sandbox");
  const [draftFsPaths, setDraftFsPaths] = createSignal<AppFsPathRule[]>([]);
  const [draftCategory, setDraftCategory] = createSignal<AppCategory | undefined>(undefined);
  const [draftFolderInput, setDraftFolderInput] = createSignal("");
  const [draftFolderAccess, setDraftFolderAccess] = createSignal<"read" | "read-write">("read-write");
  const [creating, setCreating] = createSignal(false);
  const [draftModel, setDraftModel] = createSignal(untrack(c.activeModel));
  const [draftEffort, setDraftEffort] = createSignal(untrack(c.effort) || "medium");
  const [draftEffortPreviewing, setDraftEffortPreviewing] = createSignal(false);
  const [draftModelFilter, setDraftModelFilter] = createSignal("");
  const [modelPickerOpen, setModelPickerOpen] = createSignal(false);
  const [effortPickerOpen, setEffortPickerOpen] = createSignal(false);
  let draftModelBtn: HTMLButtonElement | undefined;
  let draftEffortBtn: HTMLButtonElement | undefined;
  let draftTextarea: HTMLTextAreaElement | undefined;

  // Ready mode collapsible bottom edit bar state
  const [editOpen, setEditOpen] = createSignal(false);
  const [editPrompt, setEditPrompt] = createSignal("");
  const [sendingEdit, setSendingEdit] = createSignal(false);
  const [approvingPerms, setApprovingPerms] = createSignal(false);
  const [frameHasRuntimeError, setFrameHasRuntimeError] = createSignal(false);
  let editTextarea: HTMLTextAreaElement | undefined;

  const hostOnline = () => h.activeHost?.()?.status === "online" && h.wsOpen();

  const draftModels = () => c.models?.() ?? [];
  const filteredDraftModels = createMemo(() => {
    const q = draftModelFilter().trim().toLowerCase();
    const all = draftModels();
    if (!q) return all;
    return all.filter(
      (m) =>
        m.id.toLowerCase().includes(q) ||
        (m.name || "").toLowerCase().includes(q) ||
        (m.provider || "").toLowerCase().includes(q),
    );
  });
  const effectiveDraftModel = () => draftModel() || c.activeModel();
  const draftModelName = createMemo(() => {
    const id = effectiveDraftModel();
    const found = draftModels().find((m) => m.id === id);
    if (found?.name) return found.name;
    if (!id) return "Select model";
    return id.split("/").pop() || id;
  });

  // Keep draft model seeded once catalog loads if user hasn't picked one yet.
  createEffect(() => {
    const cur = c.activeModel();
    if (cur && !untrack(draftModel)) {
      setDraftModel(cur);
    }
  });

  // Seed draft studio when opened from New app or a starter idea.
  createEffect(() => {
    const seed = props.draftSeed;
    void seed?.nonce;
    if (props.app) return;
    setDraftPrompt(seed?.prompt ?? "");
    setDraftFsMode(seed?.fsMode ?? "sandbox");
    setDraftCategory(seed?.category);
    setDraftFsPaths([]);
    setDraftFolderInput("");
    setDraftModel(untrack(c.activeModel));
    setDraftEffort(untrack(c.effort) || "medium");
    setDraftModelFilter("");
    requestAnimationFrame(() => draftTextarea?.focus());
  });

  // Reset edit composer & frame error state when switching apps.
  createEffect(() => {
    void props.app?.id;
    setEditOpen(false);
    setEditPrompt("");
    setFrameHasRuntimeError(false);
  });

  const isLinkedSessionActive = createMemo(() => {
    const current = props.app;
    return Boolean(current?.sessionId && s.activeSessionId() === current.sessionId);
  });

  const isLinkedSessionRunning = createMemo(
    () => isLinkedSessionActive() && t.sessionStatus() === "running",
  );

  const pendingQuestion = createMemo(() =>
    isLinkedSessionActive() ? t.pendingQuestion() : null,
  );

  let lastPendingQuestion: PendingQuestion | null = null;
  const cachedPendingQuestion = createMemo(() => {
    const q = pendingQuestion();
    if (q) lastPendingQuestion = q;
    return q ?? lastPendingQuestion;
  });

  const pendingApproval = createMemo(() =>
    isLinkedSessionActive() ? t.pendingApproval() : null,
  );

  const addDraftFolder = () => {
    const path = draftFolderInput().trim();
    if (!path) return;
    setDraftFsPaths((prev) =>
      prev.some((r) => r.path === path)
        ? prev
        : [...prev, { path, access: draftFolderAccess() }],
    );
    setDraftFolderInput("");
  };

  const handleCreateSubmit = async () => {
    const text = draftPrompt().trim();
    if (!text || creating()) return;
    if (!hostOnline()) {
      ui.toast("Reconnect your PC before creating an app.", "err");
      return;
    }
    const chosenModel = effectiveDraftModel();
    const chosenEffort = draftEffort() || c.effort() || "medium";
    if (!chosenModel) {
      ui.toast("Select a model before creating an app.", "err");
      return;
    }

    // Auto-commit any typed folder path in Selected folders mode before submitting.
    let effectiveFsPaths = draftFsPaths();
    if (draftFsMode() === "folders") {
      const pendingPath = draftFolderInput().trim();
      if (pendingPath) {
        if (!effectiveFsPaths.some((r) => r.path === pendingPath)) {
          effectiveFsPaths = [...effectiveFsPaths, { path: pendingPath, access: draftFolderAccess() }];
          setDraftFsPaths(effectiveFsPaths);
        }
        setDraftFolderInput("");
      }
    }

    setCreating(true);
    try {
      const existingDraft = props.app?.phase === "draft" && props.app.sessionId ? props.app : null;
      if (existingDraft) {
        if (
          existingDraft.capabilities.fsMode !== draftFsMode() ||
          (draftFsMode() === "folders" && effectiveFsPaths.length > 0)
        ) {
          await apps.updateSettings(existingDraft.id, {
            capabilities: {
              ...existingDraft.capabilities,
              fsMode: draftFsMode(),
              fsPaths: draftFsMode() === "folders" ? effectiveFsPaths : [],
            },
          });
        }
        if (s.activeSessionId() !== existingDraft.sessionId) {
          s.selectSession(existingDraft.sessionId, undefined, { preserveView: true });
        }
        apps.markAppBuilding(existingDraft.id);
        const res = await apps.sendAppPrompt(existingDraft.sessionId, text, chosenModel);
        if (res.accepted) {
          setDraftPrompt("");
        }
        return;
      }

      const { app, sessionId } = await apps.createApp({
        description: text,
        category: draftCategory(),
        fsMode: draftFsMode(),
        fsPaths: draftFsMode() === "folders" ? effectiveFsPaths : undefined,
        model: chosenModel,
        effort: chosenEffort,
      });
      if (sessionId) {
        s.selectSession(sessionId, undefined, { preserveView: true });
      }
      ui.openAppsView?.({
        appId: app.id,
        viewMode: "app",
        inspectorOpen: false,
        inspectorTab: "status",
        draftNew: false,
      });
      if (sessionId) {
        const res = await apps.sendAppPrompt(sessionId, text, chosenModel);
        if (res.accepted) {
          setDraftPrompt("");
        }
      } else {
        setDraftPrompt("");
      }
    } catch (err) {
      setDraftPrompt(text);
      const code = (err as { code?: string } | null)?.code;
      if (code !== "secrets_locked") {
        ui.toast(err instanceof Error ? err.message : "Could not create app.", "err");
      }
    } finally {
      setCreating(false);
    }
  };

  const handleSendEdit = async () => {
    const current = props.app;
    const text = editPrompt().trim();
    if (!current || !current.sessionId || !text || sendingEdit()) return;
    if (!hostOnline()) {
      ui.toast("Reconnect your PC before requesting changes.", "err");
      return;
    }
    const chosenModel = c.activeModel();
    setSendingEdit(true);
    try {
      if (s.activeSessionId() !== current.sessionId) {
        s.selectSession(current.sessionId, undefined, { preserveView: true });
      }
      const res = await apps.sendAppPrompt(current.sessionId, text, chosenModel);
      if (res.accepted) {
        setEditPrompt("");
        if (editTextarea) editTextarea.style.height = "auto";
        setEditOpen(false);
      }
    } catch (err) {
      setEditPrompt(text);
      const code = (err as { code?: string } | null)?.code;
      if (code !== "secrets_locked") {
        ui.toast(err instanceof Error ? err.message : "Could not send request.", "err");
      }
    } finally {
      setSendingEdit(false);
    }
  };

  const handleRequestFix = (fixText: string) => {
    const current = props.app;
    if (!current || !current.sessionId) return;
    if (props.fullscreen) props.onExitFullscreen();
    setEditPrompt(fixText);
    setEditOpen(true);
    requestAnimationFrame(() => {
      if (editTextarea) {
        editTextarea.style.height = "auto";
        editTextarea.style.height = `${Math.min(120, editTextarea.scrollHeight)}px`;
        editTextarea.focus();
      }
    });
  };

  const openSessionView = () => {
    const current = props.app;
    if (!current) return;
    if (props.fullscreen) props.onExitFullscreen();
    if (current.sessionId) {
      s.selectSession(current.sessionId, undefined, { preserveView: true });
    }
    ui.setAppsRoute?.((prev) => ({ ...prev, viewMode: "session" }));
  };

  const openPermissionsDrawer = () => {
    ui.setAppsRoute?.((prev) => ({
      ...prev,
      inspectorOpen: true,
      inspectorTab: "permissions",
    }));
  };

  const approvePendingPermissions = async () => {
    const current = props.app;
    if (!current || approvingPerms() || !hostOnline()) return;
    setApprovingPerms(true);
    try {
      await apps.updateSettings(current.id, {
        capabilities: current.requestedCapabilities ?? current.capabilities,
        approvePending: true,
      });
      ui.toast("Permissions approved", "ok");
    } catch (err) {
      ui.toast(err instanceof Error ? err.message : "Could not approve permissions.", "err");
    } finally {
      setApprovingPerms(false);
    }
  };

  const isDraft = () => !props.app || props.app.phase === "draft";
  const isBuilding = () => Boolean(props.app && props.app.phase === "building");
  const isReady = () => Boolean(props.app && props.app.phase === "ready");
  let lastValidApp: AppRecord | null = null;
  const safeApp = (): AppRecord => {
    if (props.app) lastValidApp = props.app;
    return props.app ?? lastValidApp!;
  };

  return (
    <div
      class={
        props.fullscreen && isReady()
          ? "fixed inset-0 z-40 flex flex-col bg-background min-h-0 min-w-0"
          : "relative flex flex-1 min-h-0 min-w-0 flex-col bg-background overflow-hidden"
      }
    >
      {/* 1. DRAFT STUDIO */}
      <Show when={isDraft()}>
        <div class="flex-1 overflow-y-auto px-4 sm:px-6 lg:px-8 py-8 sm:py-12">
          <div class="mx-auto w-full max-w-2xl space-y-6">
            <div class="flex flex-col items-center text-center space-y-3">
              <AppIcon icon="iconoven:grid" size="xl" />
              <div class="space-y-1.5">
                <h1 class="text-xl font-medium text-fg tracking-tight">
                  What would you like to build?
                </h1>
                <p class="max-w-md text-xs sm:text-[13px] text-fg-secondary leading-relaxed">
                  Describe any personal tool, dashboard, game, or helper. It runs privately on your PC.
                </p>
              </div>
            </div>

            {/* Starter chips */}
            <div class="flex flex-wrap items-center justify-center gap-2">
              <For each={DRAFT_STARTERS}>
                {(starter) => (
                  <button
                    type="button"
                    ref={press}
                    onClick={() => {
                      setDraftPrompt(starter.prompt);
                      setDraftFsMode(starter.fsMode);
                      setDraftCategory(starter.category);
                      requestAnimationFrame(() => draftTextarea?.focus());
                    }}
                    class="inline-flex items-center gap-1.5 rounded-pill border border-border bg-surface px-3 py-1.5 text-xs text-fg-secondary hover:border-border-strong hover:bg-surface-subtle hover:text-fg transition-colors cursor-pointer"
                  >
                    <Iconify icon={starter.icon} size={13} class="text-accent shrink-0" />
                    <span>{starter.label}</span>
                  </button>
                )}
              </For>
            </div>

            {/* Draft Composer Card */}
            <div class="rounded-panel border border-border-strong bg-surface overflow-hidden focus-within:border-accent transition-colors">
              <div class="p-3.5 sm:p-4">
                <textarea
                  ref={(el) => {
                    draftTextarea = el;
                  }}
                  rows={4}
                  aria-label="Describe your app"
                  placeholder="Describe the app you want to create, what it should remember, and how you want to use it..."
                  value={draftPrompt()}
                  disabled={creating()}
                  onInput={(e) => setDraftPrompt(e.currentTarget.value)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
                      e.preventDefault();
                      void handleCreateSubmit();
                    }
                  }}
                  class="w-full resize-none bg-transparent text-sm text-fg placeholder:text-fg-muted leading-relaxed focus:outline-none min-h-[5.5rem]"
                />
              </div>

              {/* PC file access picker */}
              <div class="border-t border-border-subtle bg-surface-subtle/60 px-3.5 sm:px-4 py-3 space-y-2.5">
                <div class="flex flex-wrap items-center justify-between gap-2">
                  <div class="flex items-center gap-1.5 text-xs text-fg-secondary">
                    <Iconify icon="iconoven:folder" size={13} class="text-fg-muted shrink-0" />
                    <span>PC file access</span>
                  </div>
                  <SegmentedControl
                    size="sm"
                    label="PC file access"
                    value={draftFsMode()}
                    onChange={setDraftFsMode}
                    options={[
                      { value: "sandbox" as const, label: "App folder only" },
                      { value: "folders" as const, label: "Selected folders" },
                      { value: "full-pc" as const, label: "Full PC access" },
                    ]}
                  />
                </div>

                <Show when={draftFsMode() === "folders"}>
                  <div class="space-y-2">
                    <Show when={draftFsPaths().length > 0}>
                      <div class="flex flex-wrap gap-1.5">
                        <For each={draftFsPaths()}>
                          {(rule, idx) => (
                            <span class="inline-flex items-center gap-1.5 rounded-pill border border-border bg-surface pl-2.5 pr-1 py-0.5 text-2xs text-fg-secondary">
                              <span class="font-mono truncate max-w-[14rem]">{rule.path}</span>
                              <span class="text-fg-muted">
                                {rule.access === "read-write" ? "Read & write" : "Read only"}
                              </span>
                              <button
                                type="button"
                                onClick={() =>
                                  setDraftFsPaths((prev) => prev.filter((_, i) => i !== idx()))
                                }
                                aria-label={`Remove ${rule.path}`}
                                class="inline-flex size-4 items-center justify-center rounded-full text-fg-muted hover:bg-surface-muted hover:text-fg cursor-pointer"
                              >
                                <Iconify icon="iconoven:close" size={10} />
                              </button>
                            </span>
                          )}
                        </For>
                      </div>
                    </Show>
                    <div class="flex flex-wrap items-center gap-1.5">
                      <input
                        type="text"
                        aria-label="Folder path"
                        value={draftFolderInput()}
                        onInput={(e) => setDraftFolderInput(e.currentTarget.value)}
                        onKeyDown={(e) => {
                          if (e.key === "Enter") {
                            e.preventDefault();
                            addDraftFolder();
                          }
                        }}
                        placeholder="~/Downloads"
                        class="h-7 min-w-[10rem] flex-1 rounded-lg border border-border bg-surface px-2.5 font-mono text-2xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                      />
                      <button
                        type="button"
                        onClick={() =>
                          setDraftFolderAccess((cur) => (cur === "read" ? "read-write" : "read"))
                        }
                        class="h-7 rounded-lg border border-border bg-surface px-2 text-2xs text-fg-secondary hover:text-fg cursor-pointer"
                      >
                        {draftFolderAccess() === "read-write" ? "Read & write" : "Read only"}
                      </button>
                      <Button
                        variant="secondary"
                        size="xs"
                        disabled={!draftFolderInput().trim()}
                        onClick={addDraftFolder}
                      >
                        Add folder
                      </Button>
                    </div>
                  </div>
                </Show>

                <Show when={draftFsMode() === "full-pc"}>
                  <p class="text-2xs text-fg-muted leading-relaxed">
                    This app can read and write files anywhere on your PC. Your saved secrets and Indirect settings stay protected.
                  </p>
                </Show>
              </div>

              {/* Footer toolbar: model / effort + Create app */}
              <div class="flex flex-wrap items-center justify-between gap-2 border-t border-border-subtle px-3.5 sm:px-4 py-2.5">
                <div class="flex items-center gap-1 min-w-0">
                  <button
                    type="button"
                    ref={(el) => {
                      draftModelBtn = el;
                      press(el);
                    }}
                    data-menubtn
                    onClick={(e) => {
                      e.stopPropagation();
                      setEffortPickerOpen(false);
                      setModelPickerOpen((v) => !v);
                    }}
                    class="inline-flex h-7 max-w-[13rem] items-center gap-1.5 rounded-lg px-2 text-xs text-fg-secondary hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                  >
                    <Iconify icon="iconoven:sparkles" size={12} class="text-accent shrink-0" />
                    <span class="truncate">{draftModelName()}</span>
                    <Iconify icon="iconoven:chevron-down" size={10} class="text-fg-muted shrink-0" />
                  </button>
                  <FloatMenu
                    anchor={() => draftModelBtn}
                    open={modelPickerOpen()}
                    onClose={() => setModelPickerOpen(false)}
                    placement="top-start"
                    width="min(21rem, calc(100vw - 1.5rem))"
                    aria-label="Choose model"
                  >
                    <ModelPickerBody
                      models={draftModels}
                      filtered={filteredDraftModels}
                      filter={draftModelFilter}
                      setFilter={setDraftModelFilter}
                      activeModelId={effectiveDraftModel}
                      autoFocus={!ui.isMobile()}
                      onRefresh={c.refreshModels}
                      onPick={(id) => {
                        setDraftModel(id);
                        setModelPickerOpen(false);
                        setDraftModelFilter("");
                      }}
                    />
                  </FloatMenu>

                  <button
                    type="button"
                    ref={(el) => {
                      draftEffortBtn = el;
                      press(el);
                    }}
                    data-menubtn
                    onClick={(e) => {
                      e.stopPropagation();
                      setModelPickerOpen(false);
                      setEffortPickerOpen((v) => !v);
                    }}
                    class="inline-flex h-7 items-center gap-1 rounded-lg px-2 text-xs text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                  >
                    <span>{formatEffort(draftEffort())}</span>
                    <Iconify icon="iconoven:chevron-down" size={10} class="shrink-0" />
                  </button>
                  <FloatMenu
                    anchor={() => draftEffortBtn}
                    open={effortPickerOpen()}
                    onClose={() => setEffortPickerOpen(false)}
                    placement="top-start"
                    width="min(18rem, calc(100vw - 1.5rem))"
                    aria-label="Choose thinking effort"
                  >
                    <EffortPickerBody
                      effort={draftEffort}
                      effortPreviewing={draftEffortPreviewing}
                      activeModelName={draftModelName}
                      autoFocus={!ui.isMobile()}
                      onEffortPreviewChange={(active) => setDraftEffortPreviewing(active)}
                      onEffortPreview={(lvl: EffortLevel) => setDraftEffort(lvl)}
                      onEffortCommit={(lvl: EffortLevel) => setDraftEffort(lvl)}
                      onOpenModelPicker={() => {
                        setEffortPickerOpen(false);
                        setModelPickerOpen(true);
                      }}
                    />
                  </FloatMenu>
                </div>

                <Button
                  variant="primary"
                  size="sm"
                  loading={creating()}
                  disabled={!draftPrompt().trim() || !hostOnline()}
                  onClick={() => void handleCreateSubmit()}
                  class="rounded-lg"
                >
                  <span>Create app</span>
                  <Iconify icon="iconoven:arrow-right" size={13} />
                </Button>
              </div>
            </div>
          </div>
        </div>
      </Show>

      {/* 2. FOCUSED BUILD STAGE */}
      <Show when={isBuilding()}>
        {(() => {
          const currentApp = safeApp;
          const currentStepIdx = () => stageOrder(currentApp().buildProgress?.stage);
          const pct = () => progressPercentFor(currentApp());
          const latestUpdate = () => humanizeBuildUpdate(currentApp());

          return (
            <div class="flex-1 overflow-y-auto px-4 sm:px-6 lg:px-8 py-8 sm:py-12">
              <div class="mx-auto w-full max-w-2xl space-y-6">
                {/* Forming app preview */}
                <div class="flex flex-col items-center text-center space-y-3">
                  <AppIcon app={currentApp()} size="lg" />
                  <div class="space-y-1">
                    <h2 class="text-lg font-medium text-fg">
                      {currentApp().name || "Building your app"}
                    </h2>
                    <p class="max-w-md text-xs sm:text-[13px] text-fg-secondary leading-relaxed">
                      {currentApp().description || "Putting everything together privately on your PC."}
                    </p>
                  </div>
                </div>

                {/* Progress bar + 4 human build steps */}
                <div class="rounded-panel border border-border bg-surface p-5 space-y-4">
                  <Progress value={pct()} label="App build progress" />

                  <div class="grid grid-cols-2 sm:grid-cols-4 gap-2">
                    <For each={BUILD_STEPS}>
                      {(step, idx) => {
                        const completed = () => idx() < currentStepIdx();
                        const active = () => idx() === currentStepIdx();
                        return (
                          <div
                            class={`flex items-center gap-2 rounded-lg border px-2.5 py-2 text-2xs transition-colors ${
                              active()
                                ? "border-accent/40 bg-accent-subtle text-fg font-medium"
                                : completed()
                                  ? "border-border-subtle bg-surface-subtle text-fg-secondary"
                                  : "border-transparent bg-transparent text-fg-muted"
                            }`}
                          >
                            <Show
                              when={completed()}
                              fallback={
                                <Show
                                  when={active()}
                                  fallback={
                                    <span
                                      aria-hidden="true"
                                      class="size-1.5 rounded-full bg-border-strong shrink-0"
                                    />
                                  }
                                >
                                  <Spinner class="w-3 h-3 text-accent shrink-0" />
                                </Show>
                              }
                            >
                              <Iconify icon="iconoven:check-circle" size={13} class="text-success shrink-0" />
                            </Show>
                            <span class="truncate">{step.label}</span>
                          </div>
                        );
                      }}
                    </For>
                  </div>

                  {/* Latest human update */}
                  <div class="rounded-xl border border-border-subtle bg-surface-subtle px-3.5 py-2.5 flex items-center gap-2.5">
                    <RadialSpokeSpinner size={13} class="text-accent shrink-0" />
                    <div class="min-w-0 flex-1">
                      <p class="text-2xs text-fg-muted">Latest update</p>
                      <p class="text-xs text-fg truncate">{latestUpdate()}</p>
                    </div>
                  </div>
                </div>

                {/* App permission approval card during build */}
                <Show when={currentApp().pendingApproval}>
                  <div class="rounded-panel border border-warning/40 bg-warning-subtle/50 p-4 space-y-3">
                    <div class="flex items-start gap-2.5">
                      <Iconify icon="iconoven:shield-alert" size={16} class="text-warning shrink-0 mt-0.5" />
                      <div class="min-w-0 space-y-1">
                        <p class="text-xs font-medium text-fg">
                          This app needs your permission to continue
                        </p>
                        <ul class="space-y-0.5 text-2xs text-fg-secondary">
                          <For each={summarizeRequestedAccess(currentApp())}>
                            {(item) => <li>{item}</li>}
                          </For>
                        </ul>
                      </div>
                    </div>
                    <div class="flex flex-wrap items-center justify-end gap-2">
                      <Button variant="secondary" size="xs" onClick={openPermissionsDrawer}>
                        Review permissions
                      </Button>
                      <Button
                        variant="primary"
                        size="xs"
                        loading={approvingPerms()}
                        disabled={!hostOnline()}
                        onClick={() => void approvePendingPermissions()}
                      >
                        Approve & continue
                      </Button>
                    </div>
                  </div>
                </Show>

                {/* Live clarifying questions from the assistant */}
                <Show when={pendingQuestion()?.id} keyed>
                  {(qid) => {
                    const req = cachedPendingQuestion();
                    return req ? (
                      <QuestionPanel
                        request={{ ...req, id: qid }}
                        connected={hostOnline()}
                        submitting={t.questionSubmitting()}
                        error={t.questionError()}
                        onSubmit={t.answerQuestion}
                      />
                    ) : null;
                  }}
                </Show>

                {/* Live action approval card from the assistant */}
                <Show when={pendingApproval()}>
                  <ApprovalCard
                    pendingApproval={pendingApproval}
                    convWidthClass={() => "max-w-2xl"}
                    respondApproval={t.respondApproval}
                    accessMode={c.accessMode}
                  />
                </Show>

                {/* Footer actions */}
                <div class="flex items-center justify-center gap-2 pt-1">
                  <Button variant="ghost" size="xs" onClick={openSessionView}>
                    <Iconify icon="iconoven:message-text" size={12} />
                    <span>View session</span>
                  </Button>
                  <Show when={isLinkedSessionRunning()}>
                    <Button
                      variant="secondary"
                      size="xs"
                      onClick={() => t.cancelCurrentTurn()}
                    >
                      <Iconify icon="iconoven:stop-circle" size={12} />
                      <span>Stop</span>
                    </Button>
                  </Show>
                </div>
              </div>
            </div>
          );
        })()}
      </Show>

      {/* 3. READY: FULL-BLEED RUNNING APP VIEWPORT */}
      <Show when={isReady()}>
        {(() => {
          const currentApp = safeApp;
          return (
          <>
            {/* Permission approval strip */}
            <Show when={currentApp().pendingApproval}>
              <div class="shrink-0 border-b border-border bg-warning-subtle/60 px-4 py-2 flex flex-wrap items-center justify-between gap-2">
                <div class="flex items-center gap-2 text-xs text-fg">
                  <Iconify icon="iconoven:shield-alert" size={14} class="text-warning shrink-0" />
                  <span>This app is requesting additional permissions.</span>
                </div>
                <Button variant="primary" size="xs" onClick={openPermissionsDrawer}>
                  Review & approve
                </Button>
              </div>
            </Show>

            {/* Non-intrusive live update strip when editing the app */}
            <Show when={isLinkedSessionRunning()}>
              <div class="shrink-0 border-b border-border bg-surface-subtle px-4 py-2 flex flex-wrap items-center justify-between gap-2">
                <div class="flex items-center gap-2 min-w-0">
                  <RadialSpokeSpinner size={12} class="text-accent shrink-0" />
                  <span class="text-xs font-medium text-fg shrink-0">Updating your app</span>
                  <span class="text-xs text-fg-muted truncate hidden sm:inline">
                    {humanizeBuildUpdate(currentApp())}
                  </span>
                </div>
                <div class="flex items-center gap-1.5 shrink-0">
                  <Button variant="ghost" size="xs" onClick={openSessionView}>
                    View session
                  </Button>
                  <Button
                    variant="secondary"
                    size="xs"
                    onClick={() => t.cancelCurrentTurn()}
                  >
                    Stop
                  </Button>
                </div>
              </div>
            </Show>

            {/* Full-bleed live App frame + floating overlays */}
            <div class="relative flex flex-1 min-h-0 min-w-0 flex-col">
              <AppRuntimeFrame
                app={currentApp()}
                fullscreen={props.fullscreen}
                onExitFullscreen={props.onExitFullscreen}
                onRequestFix={currentApp().sessionId ? handleRequestFix : undefined}
                onRuntimeErrorChange={setFrameHasRuntimeError}
              />

              {/* Fullscreen floating exit button (below z-50 modals/drawers) */}
              <Show when={props.fullscreen}>
                <div class="pointer-events-none fixed top-3 right-3 z-[45]">
                  <button
                    type="button"
                    ref={press}
                    onClick={props.onExitFullscreen}
                    aria-label="Exit full screen"
                    class="pointer-events-auto inline-flex items-center gap-1.5 rounded-pill border border-border bg-surface-raised/95 px-3 py-1.5 text-xs font-medium text-fg shadow-floating backdrop-blur-sm hover:bg-surface-muted transition-colors cursor-pointer"
                  >
                    <Iconify icon="iconoven:minimize" size={12} />
                    <span>Exit full screen</span>
                  </button>
                </div>
              </Show>

              {/* Floating clarifying question / approval card while running */}
              <Show when={pendingQuestion() || pendingApproval()}>
                <div
                  class={`pointer-events-none absolute inset-x-0 z-30 flex justify-center px-4 ${
                    editOpen() || frameHasRuntimeError() ? "bottom-3" : "bottom-14"
                  }`}
                >
                  <div class="pointer-events-auto w-full max-w-xl max-h-[55dvh] overflow-y-auto rounded-panel bg-background/95 shadow-floating backdrop-blur-sm p-1">
                    <Show when={pendingQuestion()?.id} keyed>
                      {(qid) => {
                        const req = cachedPendingQuestion();
                        return req ? (
                          <QuestionPanel
                            request={{ ...req, id: qid }}
                            connected={hostOnline()}
                            submitting={t.questionSubmitting()}
                            error={t.questionError()}
                            onSubmit={t.answerQuestion}
                          />
                        ) : null;
                      }}
                    </Show>
                    <Show when={pendingApproval()}>
                      <ApprovalCard
                        pendingApproval={pendingApproval}
                        convWidthClass={() => "max-w-xl"}
                        respondApproval={t.respondApproval}
                        accessMode={c.accessMode}
                      />
                    </Show>
                  </div>
                </div>
              </Show>

              {/* Floating "Edit app" pill (hidden when fullscreen, expanded, no linked session, or runtime error banner is visible) */}
              <Show when={!props.fullscreen && !editOpen() && !frameHasRuntimeError() && Boolean(currentApp().sessionId)}>
                <div class="pointer-events-none absolute inset-x-0 bottom-3 z-20 flex justify-center px-4">
                  <button
                    type="button"
                    ref={press}
                    onClick={() => {
                      setEditOpen(true);
                      requestAnimationFrame(() => editTextarea?.focus());
                    }}
                    class="pointer-events-auto inline-flex items-center gap-1.5 rounded-pill border border-border bg-surface-raised/95 px-3.5 py-1.5 text-xs font-medium text-fg-secondary shadow-floating backdrop-blur-sm hover:border-border-strong hover:text-fg transition-colors cursor-pointer"
                  >
                    <Iconify icon="iconoven:sparkles" size={12} class="text-accent shrink-0" />
                    <span>Edit app</span>
                  </button>
                </div>
              </Show>
            </div>

            {/* Expanded bottom Edit composer sits strictly below the frame viewport so overlays never overlap */}
            <Show when={!props.fullscreen && editOpen() && Boolean(currentApp().sessionId)}>
              <div class="shrink-0 border-t border-border bg-background px-4 py-2.5">
                <div class="mx-auto flex w-full max-w-2xl items-end gap-2 rounded-xl border border-border-strong bg-surface px-3 py-2 focus-within:border-accent transition-colors">
                  <textarea
                    ref={(el) => {
                      editTextarea = el;
                    }}
                    rows={1}
                    aria-label="Ask for changes to this app"
                    placeholder="Ask for a new feature, layout tweak, or fix..."
                    value={editPrompt()}
                    onInput={(e) => {
                      setEditPrompt(e.currentTarget.value);
                      const el = e.currentTarget;
                      el.style.height = "auto";
                      el.style.height = `${Math.min(120, el.scrollHeight)}px`;
                    }}
                    onKeyDown={(e) => {
                      if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
                        e.preventDefault();
                        void handleSendEdit();
                      } else if (e.key === "Escape") {
                        e.preventDefault();
                        setEditOpen(false);
                      }
                    }}
                    class="max-h-[120px] min-h-[1.75rem] flex-1 resize-none bg-transparent py-1 text-xs sm:text-[13px] text-fg placeholder:text-fg-muted focus:outline-none leading-relaxed"
                  />
                  <button
                    type="button"
                    ref={press}
                    onClick={() => setEditOpen(false)}
                    aria-label="Collapse edit bar"
                    data-rc-tip="Hide"
                    class="ui-icon-button h-7 w-7 shrink-0 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg"
                  >
                    <Iconify icon="iconoven:chevron-down" size={14} />
                  </button>
                  <Button
                    variant="primary"
                    size="xs"
                    loading={sendingEdit()}
                    disabled={!editPrompt().trim() || !hostOnline()}
                    onClick={() => void handleSendEdit()}
                    class="rounded-lg shrink-0"
                  >
                    <Iconify icon="iconoven:send" size={12} />
                    <span>Send</span>
                  </Button>
                </div>
              </div>
            </Show>
          </>
          );
        })()}
      </Show>
    </div>
  );
}
