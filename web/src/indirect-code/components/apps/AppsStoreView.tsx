import { createMemo, createSignal, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Button } from "../../../ds/components/button";
import { Menu, MenuItem, MenuSeparator } from "../../../ds/components/menu";
import { Tabs } from "../../../ds/components/tabs";
import { press } from "../../../ds/motion/press";
import { useAppsCtx, useHost, useModal, useUI } from "../../ctx";
import type { AppCategory, AppFsAccessMode, AppRecord } from "../../types";
import { InventorySearch } from "../plugins/Inventory";
import { RadialSpokeSpinner } from "../LiveIndicators";
import { AppIcon } from "./AppIcon";

type StoreCategoryTab = "all" | "games" | "dashboards" | "productivity" | "ai" | "utilities" | "media";

interface StarterIdea {
  title: string;
  description: string;
  icon: string;
  category: AppCategory;
  suggestedFsMode: AppFsAccessMode;
  prompt: string;
}

const STARTER_IDEAS: StarterIdea[] = [
  {
    title: "Game guide & tracker",
    description: "Quests, builds, checklists, and timers.",
    icon: "iconoven:gamepad",
    category: "games",
    suggestedFsMode: "sandbox",
    prompt:
      "Build a clean game guide and progress tracker with quest checklists, character build loadouts, crafting recipes, and a quick search bar.",
  },
  {
    title: "PC file organizer",
    description: "Sort downloads and tidy folders safely.",
    icon: "iconoven:folder-open",
    category: "utilities",
    suggestedFsMode: "folders",
    prompt:
      "Build a PC file organizer that scans folders I pick, groups files by type and age, highlights large or duplicate items, and previews cleanup plans before moving anything.",
  },
  {
    title: "Personal dashboard",
    description: "Daily goals, habits, notes, and focus timer.",
    icon: "iconoven:layout-dashboard",
    category: "dashboards",
    suggestedFsMode: "sandbox",
    prompt:
      "Build a calm personal daily dashboard with top priorities, habit streaks, scratchpad notes, and a focus timer that saves my progress.",
  },
  {
    title: "Daily study studio",
    description: "Flashcards, spaced review, and AI quizzes.",
    icon: "iconoven:graduation-cap",
    category: "ai",
    suggestedFsMode: "sandbox",
    prompt:
      "Build a daily study studio where I can organize decks of flashcards, run spaced-repetition reviews, and generate quick practice quizzes with built-in AI.",
  },
];

function launcherBadge(app: AppRecord): {
  kind: "none" | "running" | "spinning" | "warning" | "danger";
  label: string;
} {
  if (app.pendingApproval) return { kind: "warning", label: "Needs approval" };
  if (app.phase === "building") return { kind: "spinning", label: "Building" };
  if (app.runtimeStatus === "starting") return { kind: "spinning", label: "Starting" };
  if (app.runtimeStatus === "error") return { kind: "danger", label: "Needs attention" };
  if (app.runtimeStatus === "running") return { kind: "running", label: "Running" };
  return { kind: "none", label: "" };
}

function AppLauncherTile(props: {
  app: AppRecord;
  hostOnline: () => boolean;
  onOpenApp: (app: AppRecord) => void;
  onOpenSession: (app: AppRecord) => void;
  onOpenSettings: (app: AppRecord) => void;
}) {
  const apps = useAppsCtx();
  const m = useModal();
  const ui = useUI();

  const [menuOpen, setMenuOpen] = createSignal(false);
  let menuBtnEl: HTMLButtonElement | undefined;

  const badge = () => launcherBadge(props.app);
  const busy = () => apps.isAppBusy(props.app.id);
  const isRunning = () =>
    props.app.runtimeStatus === "running" || props.app.runtimeStatus === "starting";
  const tipText = () => {
    const desc = (props.app.description || "").trim();
    const st = badge().label;
    if (st && desc) return `${st} · ${desc}`;
    return desc || st || undefined;
  };

  const handleToggleRuntime = async () => {
    if (!props.hostOnline() || busy()) return;
    try {
      if (isRunning()) {
        await apps.stopApp(props.app.id);
      } else {
        await apps.startApp(props.app.id);
      }
    } catch (err) {
      ui.toast(err instanceof Error ? err.message : "Could not update app state.", "err");
    }
  };

  return (
    <div
      data-app-card={props.app.id}
      class="rc-app-launcher-tile group relative flex w-full max-w-[128px] flex-col items-center"
    >
      <div class="relative inline-flex">
        <button
          type="button"
          ref={press}
          onClick={() => props.onOpenApp(props.app)}
          aria-label={`Open ${props.app.name || "Untitled app"}`}
          data-rc-tip={tipText()}
          class="rc-app-launcher-trigger relative inline-flex rounded-2xl p-1 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent cursor-pointer"
        >
          <span class="relative inline-flex">
            <AppIcon
              app={props.app}
              size="xl"
              class="rc-app-launcher-icon !w-[72px] !h-[72px] sm:!w-[80px] sm:!h-[80px]"
            />

            <Show when={badge().kind === "spinning"}>
              <span
                aria-label={badge().label}
                class="pointer-events-none absolute -bottom-1 -right-1 inline-flex size-5 items-center justify-center rounded-full bg-surface border border-border shadow-resting"
              >
                <RadialSpokeSpinner size={11} class="text-accent" />
              </span>
            </Show>

            <Show when={badge().kind === "warning" || badge().kind === "danger"}>
              <span
                aria-label={badge().label}
                class="pointer-events-none absolute -bottom-0.5 -right-0.5 inline-flex size-3.5 items-center justify-center rounded-full bg-background ring-1 ring-border-subtle"
              >
                <span
                  class={`size-2 rounded-full ${badge().kind === "danger" ? "bg-danger" : "bg-warning"}`}
                  aria-hidden="true"
                />
              </span>
            </Show>
          </span>
        </button>

        <button
          type="button"
          ref={(el) => {
            menuBtnEl = el;
            press(el);
          }}
          aria-haspopup="menu"
          aria-expanded={menuOpen()}
          aria-label={
            badge().kind === "running"
              ? `Running · More actions for ${props.app.name || "app"}`
              : `More actions for ${props.app.name || "app"}`
          }
          data-rc-tip={badge().kind === "running" ? "Running · App actions" : "App actions"}
          data-running={badge().kind === "running" ? "true" : undefined}
          onClick={(e) => {
            e.stopPropagation();
            setMenuOpen((v) => !v);
          }}
          class={`rc-app-tile-menu-btn absolute -top-1 -right-1 inline-flex size-6 items-center justify-center rounded-full border shadow-resting backdrop-blur-xs transition-all focus-visible:opacity-100 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent cursor-pointer ${
            badge().kind === "running"
              ? "border-success/50 bg-success-subtle text-success hover:border-success hover:bg-success-subtle"
              : "border-border bg-surface/95 text-fg-muted hover:border-border-strong hover:text-fg"
          } ${menuOpen() ? "opacity-100" : ""}`}
        >
          <Iconify icon="iconoven:more-horizontal" size={13} />
        </button>

        <Menu
          open={menuOpen()}
          onClose={() => setMenuOpen(false)}
          anchor={() => menuBtnEl}
          placement="bottom-end"
          label={`Actions for ${props.app.name || "app"}`}
        >
          <MenuItem
            icon="iconoven:arrow-right"
            onSelect={() => props.onOpenApp(props.app)}
          >
            {props.app.phase === "building" ? "View progress" : "Open"}
          </MenuItem>
          <Show when={props.app.hasBackend && props.app.phase === "ready"}>
            <MenuItem
              icon={isRunning() ? "iconoven:stop-circle" : "iconoven:play"}
              disabled={!props.hostOnline() || busy()}
              onSelect={() => void handleToggleRuntime()}
            >
              {isRunning() ? "Stop app" : "Start app"}
            </MenuItem>
          </Show>
          <MenuSeparator />
          <MenuItem
            icon="iconoven:message-text"
            onSelect={() => props.onOpenSession(props.app)}
          >
            Conversation
          </MenuItem>
          <MenuItem
            icon="iconoven:settings"
            onSelect={() => props.onOpenSettings(props.app)}
          >
            Settings
          </MenuItem>
          <MenuSeparator />
          <MenuItem
            icon="iconoven:trash"
            danger
            disabled={!props.hostOnline() || busy()}
            onSelect={() => {
              const target = props.app;
              void m
                .showConfirm({
                  title: `Delete ${target.name || "this app"}?`,
                  message:
                    "Permanently removes this app, its saved data, and its assistant conversation.",
                  confirmText: "Delete",
                  cancelText: "Cancel",
                  danger: true,
                })
                .then(async (ok) => {
                  if (!ok) return;
                  try {
                    await apps.deleteApp(target.id);
                  } catch (err) {
                    ui.toast(
                      err instanceof Error ? err.message : "Could not delete app.",
                      "err",
                    );
                  }
                });
            }}
          >
            Delete
          </MenuItem>
        </Menu>
      </div>

      <button
        type="button"
        tabIndex={-1}
        onClick={() => props.onOpenApp(props.app)}
        class="mt-1.5 w-full max-w-[112px] sm:max-w-[120px] text-center text-[13px] font-medium leading-snug text-fg line-clamp-2 break-words cursor-pointer"
      >
        {props.app.name || "Untitled app"}
      </button>
    </div>
  );
}

export function AppsStoreView(props: {
  onNewApp: (seed?: { prompt?: string; fsMode?: AppFsAccessMode; category?: AppCategory }) => void;
  onOpenApp: (app: AppRecord, viewMode?: "app" | "session", openInspector?: boolean) => void;
}) {
  const apps = useAppsCtx();
  const h = useHost();

  const [categoryTab, setCategoryTab] = createSignal<StoreCategoryTab>("all");
  const [runningOnly, setRunningOnly] = createSignal(false);
  const [query, setQuery] = createSignal("");

  const hostStatus = () => h.activeHost?.()?.status || "offline";
  const hostOnline = () => hostStatus() === "online" && h.wsOpen();

  const allApps = createMemo(() => apps.apps());
  const runningCount = createMemo(() => apps.runningCount());

  const filteredApps = createMemo(() => {
    const onlyRunning = runningOnly();
    const tab = categoryTab();
    const q = query().trim().toLowerCase();
    return allApps().filter((app) => {
      if (onlyRunning) {
        if (app.runtimeStatus !== "running" && app.runtimeStatus !== "starting") return false;
      } else if (tab !== "all") {
        if (app.category !== tab) return false;
      }
      if (!q) return true;
      return (
        app.name.toLowerCase().includes(q) ||
        app.description.toLowerCase().includes(q) ||
        app.category.toLowerCase().includes(q)
      );
    });
  });

  return (
    <div class="rc-inventory flex-1 min-w-0 overflow-y-auto">
      <div class="rc-inventory-topbar-wrap sticky top-0 z-10 border-b border-border-subtle backdrop-blur-sm">
        <div class="rc-inventory-topbar mx-auto flex h-11 w-full max-w-5xl items-center justify-between gap-2 px-4 sm:px-6 lg:px-8">
          <div class="rc-inventory-nav min-w-0 flex-1">
            <Tabs
              id="rc-apps-store-tabs"
              variant="line"
              label="App categories"
              value={runningOnly() ? ("" as StoreCategoryTab) : categoryTab()}
              onChange={(next) => {
                setRunningOnly(false);
                setCategoryTab(next);
              }}
              items={[
                {
                  value: "all" as const,
                  label: (
                    <span class="inline-flex items-center gap-1.5">
                      <span>All</span>
                      <Show when={allApps().length > 0}>
                        <span class="text-2xs text-fg-muted tabular-nums">{allApps().length}</span>
                      </Show>
                    </span>
                  ),
                },
                { value: "games" as const, label: "Games" },
                { value: "dashboards" as const, label: "Dashboards" },
                { value: "productivity" as const, label: "Productivity" },
                { value: "ai" as const, label: "AI tools" },
                { value: "utilities" as const, label: "Utilities" },
                { value: "media" as const, label: "Media" },
              ]}
            />
          </div>

          <div class="flex shrink-0 items-center gap-1.5">
            <button
              type="button"
              ref={press}
              aria-pressed={runningOnly()}
              data-apps-running-filter
              data-rc-tip={
                runningOnly() ? "Show all apps" : "Filter running apps"
              }
              onClick={() => setRunningOnly((v) => !v)}
              class={`inline-flex h-7 items-center gap-1.5 rounded-lg border px-2.5 text-xs font-medium transition-colors cursor-pointer select-none ${
                runningOnly()
                  ? "border-success/60 bg-success-subtle text-success ring-1 ring-success/25"
                  : runningCount() > 0
                    ? "border-success/40 bg-success-subtle/80 text-success hover:border-success/60 hover:bg-success-subtle"
                    : "border-border bg-surface text-fg-secondary hover:bg-surface-muted hover:text-fg"
              }`}
            >
              <Iconify icon="iconoven:play" size={11} class="shrink-0" />
              <span>Running</span>
              <Show when={runningCount() > 0}>
                <span class="font-mono text-2xs tabular-nums">{runningCount()}</span>
              </Show>
            </button>

            <Button
              variant="primary"
              size="xs"
              disabled={!hostOnline()}
              onClick={() => props.onNewApp()}
              class="rounded-lg"
            >
              <Iconify icon="iconoven:plus" size={12} />
              <span>New app</span>
            </Button>
          </div>
        </div>
      </div>

      <div class="mx-auto w-full max-w-5xl px-4 py-6 sm:px-6 lg:px-8 space-y-6">
        <Show when={!hostOnline()}>
          <div
            role="status"
            class="flex items-center gap-2.5 rounded-xl border border-border-subtle bg-surface-subtle/50 px-3.5 py-2.5 text-xs text-fg-secondary"
          >
            <span class="size-1.5 shrink-0 rounded-full bg-warning" aria-hidden="true" />
            <span class="min-w-0">
              <span class="font-medium text-fg">
                {hostStatus() === "updating" ? "Your PC is updating" : "Your PC is offline"}
              </span>
              {". Reconnect "}
              {h.activeHost?.()?.name || "your PC"}
              {" to launch or create apps."}
            </span>
          </div>
        </Show>

        <Show
          when={allApps().length > 0}
          fallback={
            <div class="mx-auto max-w-xl py-8 sm:py-12 space-y-8">
              <div class="flex flex-col items-center text-center space-y-3">
                <AppIcon icon="iconoven:grid" size="xl" class="rc-app-launcher-icon" />
                <div class="space-y-1.5">
                  <h2 class="text-lg font-medium text-fg">
                    Your personal apps
                  </h2>
                  <p class="max-w-sm text-xs sm:text-[13px] text-fg-secondary leading-relaxed">
                    Private tools, dashboards, games, and helpers built for you, running right on your PC.
                  </p>
                </div>
                <div class="pt-1">
                  <Button
                    variant="primary"
                    size="sm"
                    disabled={!hostOnline()}
                    onClick={() => props.onNewApp()}
                    class="rounded-lg"
                  >
                    <Iconify icon="iconoven:plus" size={13} />
                    <span>Create your first app</span>
                  </Button>
                </div>
              </div>

              <div class="space-y-3.5">
                <p class="text-2xs font-medium text-fg-muted text-center">
                  Start from an idea
                </p>
                <div class="grid grid-cols-2 sm:grid-cols-4 gap-x-4 gap-y-6 justify-items-center">
                  <For each={STARTER_IDEAS}>
                    {(idea) => (
                      <button
                        type="button"
                        ref={press}
                        disabled={!hostOnline()}
                        data-rc-tip={idea.description}
                        onClick={() =>
                          props.onNewApp({
                            prompt: idea.prompt,
                            fsMode: idea.suggestedFsMode,
                            category: idea.category,
                          })
                        }
                        class="rc-app-launcher-trigger group flex w-full max-w-[128px] flex-col items-center rounded-2xl p-1 text-center focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent cursor-pointer disabled:opacity-50"
                      >
                        <AppIcon
                          app={{ name: idea.title, category: idea.category, icon: idea.icon }}
                          size="xl"
                          class="rc-app-launcher-icon !w-[68px] !h-[68px]"
                        />
                        <span class="mt-2.5 text-[13px] font-medium leading-snug text-fg">
                          {idea.title}
                        </span>
                      </button>
                    )}
                  </For>
                </div>
              </div>
            </div>
          }
        >
          <div class="mx-auto max-w-md">
            <InventorySearch
              label="Search apps"
              placeholder="Search your apps..."
              clearLabel="Clear app search"
              value={query()}
              onChange={setQuery}
            />
          </div>

          <Show
            when={filteredApps().length > 0}
            fallback={
              <div class="flex flex-col items-center justify-center rounded-2xl border border-border-subtle bg-surface/60 py-14 px-4 text-center space-y-2">
                <Iconify icon="iconoven:grid" size={20} class="text-fg-muted" />
                <p class="text-sm font-medium text-fg">
                  {query().trim()
                    ? `No apps match "${query().trim()}"`
                    : runningOnly()
                      ? "No apps are running right now."
                      : "No apps in this category yet."}
                </p>
                <p class="text-xs text-fg-muted">
                  Try another category or create a new app.
                </p>
              </div>
            }
          >
            <div class="grid grid-cols-3 sm:grid-cols-4 md:grid-cols-5 lg:grid-cols-6 gap-x-4 gap-y-7 sm:gap-x-6 sm:gap-y-8 justify-items-center pt-2">
              <For each={filteredApps()}>
                {(app) => (
                  <AppLauncherTile
                    app={app}
                    hostOnline={hostOnline}
                    onOpenApp={(a) => props.onOpenApp(a, "app", false)}
                    onOpenSession={(a) => props.onOpenApp(a, "session", false)}
                    onOpenSettings={(a) => props.onOpenApp(a, "app", true)}
                  />
                )}
              </For>

              <div class="flex w-full max-w-[128px] flex-col items-center">
                <button
                  type="button"
                  ref={press}
                  disabled={!hostOnline()}
                  onClick={() => props.onNewApp()}
                  aria-label="Create new app"
                  class="rc-app-launcher-trigger flex flex-col items-center rounded-2xl p-1 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent cursor-pointer disabled:opacity-50"
                >
                  <span class="rc-app-launcher-icon rc-app-squircle !w-[72px] !h-[72px] sm:!w-[80px] sm:!h-[80px] !border-dashed !border-border-strong/65 !bg-surface/55 text-fg-muted hover:!text-fg">
                    <Iconify icon="iconoven:plus" size={26} />
                  </span>
                  <span class="mt-2.5 text-[13px] font-medium leading-snug text-fg-secondary">
                    New app
                  </span>
                </button>
              </div>
            </div>
          </Show>
        </Show>
      </div>
    </div>
  );
}
