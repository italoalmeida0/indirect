import { createSignal, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Button } from "../../../ds/components/button";
import { Spinner } from "../../../ds/components/controls";
import { useAppsCtx, useHost, useSession, useUI } from "../../ctx";
import type { AppCategory, AppFsAccessMode, AppRecord } from "../../types";
import { AppsStoreView } from "./AppsStoreView";
import { AppWorkspaceView } from "./AppWorkspaceView";

export function AppsView(props: {
  fullscreen: boolean;
  onExitFullscreen: () => void;
}) {
  const apps = useAppsCtx();
  const h = useHost();
  const s = useSession();
  const ui = useUI();

  let seedNonce = 0;
  const [draftSeed, setDraftSeed] = createSignal<
    { nonce: number; prompt: string; fsMode: AppFsAccessMode; category?: AppCategory } | undefined
  >(undefined);

  const route = () =>
    ui.appsRoute?.() ?? {
      appId: "",
      viewMode: "app" as const,
      inspectorOpen: false,
      inspectorTab: "status" as const,
      draftNew: false,
    };

  const activeApp = () => (route().appId ? apps.appById(route().appId) : null);
  const inWorkspace = () => Boolean(route().draftNew || route().appId);
  const missingRequestedApp = () => Boolean(!route().draftNew && route().appId && !activeApp());
  const hostConnecting = () => h.connectionState() === "connecting";

  const handleNewApp = (seed?: {
    prompt?: string;
    fsMode?: AppFsAccessMode;
    category?: AppCategory;
  }) => {
    setDraftSeed({
      nonce: ++seedNonce,
      prompt: seed?.prompt ?? "",
      fsMode: seed?.fsMode ?? "sandbox",
      category: seed?.category,
    });
    ui.openAppsView?.({
      appId: "",
      viewMode: "app",
      inspectorOpen: false,
      inspectorTab: "status",
      draftNew: true,
    });
  };

  const handleOpenApp = (
    app: AppRecord,
    viewMode: "app" | "session" = "app",
    openInspector = false,
  ) => {
    setDraftSeed(undefined);
    if (app.sessionId) {
      s.selectSession(app.sessionId, undefined, { preserveView: true });
    }
    ui.openAppsView?.({
      appId: app.id,
      viewMode,
      inspectorOpen: openInspector,
      inspectorTab: app.pendingApproval ? "permissions" : "status",
      draftNew: false,
    });
  };

  return (
    <Show
      when={inWorkspace()}
      fallback={
        <AppsStoreView onNewApp={handleNewApp} onOpenApp={handleOpenApp} />
      }
    >
      <Show
        when={!missingRequestedApp()}
        fallback={
          <div class="flex flex-1 flex-col items-center justify-center p-6 text-center">
            <Show
              when={!hostConnecting()}
              fallback={
                <div class="flex items-center gap-2 text-xs text-fg-muted">
                  <Spinner class="w-4 h-4 text-accent" />
                  <span>Loading app...</span>
                </div>
              }
            >
              <div class="max-w-sm space-y-3 rounded-panel border border-border bg-surface p-6">
                <div class="mx-auto inline-flex h-10 w-10 items-center justify-center rounded-xl bg-surface-subtle text-fg-muted">
                  <Iconify icon="iconoven:grid" size={18} />
                </div>
                <div class="space-y-1">
                  <p class="text-sm font-medium text-fg">App not found</p>
                  <p class="text-xs text-fg-secondary leading-relaxed">
                    This app may have been removed or belongs to another PC.
                  </p>
                </div>
                <Button
                  variant="secondary"
                  size="xs"
                  onClick={() => ui.openAppsView?.()}
                >
                  Back to apps
                </Button>
              </div>
            </Show>
          </div>
        }
      >
        <AppWorkspaceView
          app={activeApp()}
          draftSeed={draftSeed()}
          fullscreen={props.fullscreen}
          onExitFullscreen={props.onExitFullscreen}
        />
      </Show>
    </Show>
  );
}
