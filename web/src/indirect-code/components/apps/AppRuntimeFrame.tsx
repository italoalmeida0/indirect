import {
  batch,
  createEffect,
  createMemo,
  createSignal,
  on,
  onCleanup,
  onMount,
  Show,
  untrack,
} from "solid-js";
import { authHeaders } from "../../../api";
import { Icon as Iconify } from "../../../components/icon";
import { Button } from "../../../ds/components/button";
import { Spinner } from "../../../ds/components/controls";
import { useAppsCtx, useComposerCtx, useHost } from "../../ctx";
import type { AppRecord } from "../../types";
import { EFFORT_SPECS } from "../../utils/effortSpec";
import { createWidgetAiController } from "../generative-ui/ai-client";
import {
  attachGuBridge,
  MAX_STATE_CHARS,
  parseSavedStateJSON,
  postGuAiContext,
  postGuAiEvent,
  postGuFullscreen,
  postGuTheme,
  widgetAccent,
  widgetTheme,
  type WidgetAiContext,
} from "../generative-ui/bridge";

const AI_EFFORTS = EFFORT_SPECS.map((e) => ({
  id: e.level,
  label: e.title,
  description: e.desc,
}));

function capabilitySummaryList(app: AppRecord): string[] {
  const out: string[] = [];
  if (app.capabilities.ai) out.push("ai");
  if (app.capabilities.notifications) out.push("notifications");
  if (app.capabilities.runCommands) out.push("shell");
  if (app.capabilities.fsMode === "full-pc") out.push("fs:full-pc");
  else if (app.capabilities.fsMode === "folders") out.push("fs:folders");
  else out.push("fs:sandbox");
  if (app.capabilities.allowAllWebsites) out.push("network:all");
  else if (app.capabilities.allowedDomains.length > 0) out.push("network:domains");
  if (app.capabilities.allowLocalNetwork) out.push("network:local");
  if (app.capabilities.secrets.length > 0) out.push("secrets");
  return out;
}

function backendStatusForMeta(app: AppRecord): string {
  if (!app.hasBackend) return "ready";
  if (app.runtimeStatus === "running") return "connected";
  return app.runtimeStatus;
}

function isAllowedRenderUrl(raw: unknown): raw is string {
  if (typeof raw !== "string") return false;
  const trimmed = raw.trim();
  return trimmed.startsWith("/api/indirect-code/apps/render/");
}

function readSavedAppStateJSON(hostId: string, appId: string): string {
  if (!hostId || !appId || typeof localStorage === "undefined") return "{}";
  try {
    const raw = localStorage.getItem(`gu:app-state:${hostId}:${appId}`);
    if (!raw || raw.length > MAX_STATE_CHARS) return "{}";
    const parsed = parseSavedStateJSON(raw);
    if (!parsed) return "{}";
    const serialized = JSON.stringify(parsed);
    return serialized.length <= MAX_STATE_CHARS ? serialized : "{}";
  } catch {
    return "{}";
  }
}

function humanizeLoadError(raw: string): string {
  const msg = (raw || "").trim();
  if (!msg) return "Could not open this app right now.";
  if (/offline|reconnect|connection lost|switched pc/i.test(msg)) {
    return "Your PC is offline. Reconnect to open this app.";
  }
  if (/timed?\s*out/i.test(msg)) {
    return "This app took too long to open. Try reloading it.";
  }
  if (/not found|missing|no bundle|enoent/i.test(msg)) {
    return "This app isn't ready to open yet. Try reloading or ask the assistant to fix it.";
  }
  if (
    /compil|transpil|syntax|sucrase|obscura|import|module|manifest|quickjs|qjs|rpc|daemon|ipc|sqlite|ndjson|sandbox|runtime|worker|\b(?:btdby4|gen-ui|unish|slot|sse|db\.bt4|iframe|supervisor|ast)\b|internal server|status\s*5\d\d|unexpected token|referenceerror|typeerror|error:|\n/i.test(
      msg,
    ) ||
    msg.length > 160
  ) {
    return "This app ran into a startup error. Try reloading it or ask the assistant to fix it.";
  }
  return msg;
}

export function AppRuntimeFrame(props: {
  app: AppRecord;
  fullscreen?: boolean;
  onRequestFix?: (errorMessage: string) => void;
  onExitFullscreen?: () => void;
  onRuntimeErrorChange?: (hasError: boolean) => void;
}) {
  const apps = useAppsCtx();
  const h = useHost();
  const c = useComposerCtx();

  const [iframeEl, setIframeEl] = createSignal<HTMLIFrameElement | null>(null);
  const [frameUrl, setFrameUrl] = createSignal("");
  const [loading, setLoading] = createSignal(true);
  const [loadError, setLoadError] = createSignal("");
  const [runtimeError, setRuntimeError] = createSignal("");
  const [reloadSeq, setReloadSeq] = createSignal(0);
  const [theme, setTheme] = createSignal(widgetTheme());
  const [accent, setAccent] = createSignal(widgetAccent());

  // Primitive memos so status/metadata updates on props.app never tear down
  // active RPC/event/AI bridges or abort in-flight requests.
  const currentAppId = createMemo(() => props.app.id);
  const currentBuildHash = createMemo(() => props.app.buildHash);

  const aiController = createWidgetAiController();
  const inFlightRpcs = new Map<string, AbortController>();

  const abortAllRpcs = () => {
    for (const [id, ac] of inFlightRpcs.entries()) {
      inFlightRpcs.delete(id);
      try {
        ac.abort();
      } catch {}
    }
  };

  onCleanup(() => {
    abortAllRpcs();
    aiController.abort();
    props.onRuntimeErrorChange?.(false);
  });

  createEffect(() => {
    props.onRuntimeErrorChange?.(Boolean(runtimeError()));
  });

  createEffect(() => {
    if (!frameUrl() || loadError()) {
      setIframeEl(null);
    }
  });

  // Sync host theme & accent changes instantaneously into the running app.
  onMount(() => {
    const syncAppearance = () => {
      setTheme(widgetTheme());
      setAccent(widgetAccent());
    };
    const observer = new MutationObserver(syncAppearance);
    observer.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ["data-theme", "data-accent", "class"],
    });
    onCleanup(() => observer.disconnect());
  });

  const aiContext = createMemo<WidgetAiContext & { hostId?: string }>(() => ({
    hostId: h.activeHostId() || undefined,
    model: c.activeModel(),
    modelName: c.activeModelName(),
    effort: c.effort(),
    efforts: AI_EFFORTS,
    models: (c.models?.() ?? []).map((m) => ({
      id: m.id,
      name: m.name,
      provider: m.provider,
      context: m.context,
      output: m.output,
    })),
  }));

  const currentMeta = createMemo(() => ({
    id: props.app.id,
    name: props.app.name,
    description: props.app.description,
    capabilities: capabilitySummaryList(props.app),
    backendStatus: backendStatusForMeta(props.app),
  }));

  const postMeta = (win: Window | null | undefined) => {
    if (!win) return;
    try {
      win.postMessage({ __app: "meta", meta: untrack(currentMeta) }, "*");
    } catch {}
  };

  const syncAllHostState = (win: Window | null | undefined) => {
    if (!win) return;
    postGuTheme(win, { theme: untrack(theme), accent: untrack(accent) });
    postGuFullscreen(win, Boolean(props.fullscreen));
    const ac = untrack(aiContext);
    postGuAiContext(win, {
      model: ac.model,
      modelName: ac.modelName,
      effort: ac.effort,
      efforts: ac.efforts,
      models: ac.models,
    });
    postMeta(win);
  };

  createEffect(() => {
    const win = iframeEl()?.contentWindow;
    const t = theme();
    const a = accent();
    if (win) postGuTheme(win, { theme: t, accent: a });
  });

  createEffect(() => {
    const win = iframeEl()?.contentWindow;
    const fs = Boolean(props.fullscreen);
    if (win) postGuFullscreen(win, fs);
  });

  createEffect(() => {
    const win = iframeEl()?.contentWindow;
    const ac = aiContext();
    if (!win) return;
    postGuAiContext(win, {
      model: ac.model,
      modelName: ac.modelName,
      effort: ac.effort,
      efforts: ac.efforts,
      models: ac.models,
    });
  });

  createEffect(() => {
    const win = iframeEl()?.contentWindow;
    const meta = currentMeta();
    if (!win) return;
    try {
      win.postMessage({ __app: "meta", meta }, "*");
    } catch {}
  });

  // Fetch bundle from host and publish private ticket-signed frame URL.
  let loadGen = 0;
  let loadedTargetKey = "";
  createEffect(
    on(
      () =>
        [
          h.activeHostId(),
          currentAppId(),
          currentBuildHash(),
          reloadSeq(),
          h.wsOpen(),
        ] as const,
      ([hostId, appId, buildHash, seq, wsOpen]) => {
        const targetKey = `${hostId}::${appId}::${buildHash}::${seq}`;

        if (!hostId || !appId) {
          loadGen++;
          loadedTargetKey = "";
          abortAllRpcs();
          aiController.abort();
          batch(() => {
            setFrameUrl("");
            setIframeEl(null);
            setLoadError("");
            setLoading(false);
          });
          return;
        }

        // Keep an already-mounted iframe alive across brief WS reconnect blips.
        if (untrack(frameUrl) && loadedTargetKey === targetKey) {
          return;
        }

        const myGen = ++loadGen;
        const fetchAc = new AbortController();
        abortAllRpcs();
        aiController.abort();

        onCleanup(() => {
          fetchAc.abort();
        });

        if (!wsOpen) {
          loadedTargetKey = "";
          batch(() => {
            setFrameUrl("");
            setIframeEl(null);
            setLoading(false);
            setLoadError("Reconnect your PC to open this app.");
          });
          return;
        }

        loadedTargetKey = "";
        batch(() => {
          setLoading(true);
          setLoadError("");
          setRuntimeError("");
          setFrameUrl("");
          setIframeEl(null);
        });

        void (async () => {
          try {
            const bundle = await apps.fetchBundle(appId);
            if (myGen !== loadGen || fetchAc.signal.aborted) return;

            const stateJSON = readSavedAppStateJSON(hostId, appId);
            const res = await fetch("/api/indirect-code/apps/frame", {
              method: "POST",
              headers: {
                "Content-Type": "application/json",
                ...authHeaders(),
              },
              body: JSON.stringify({
                hostId,
                appId,
                theme: untrack(theme),
                accent: untrack(accent),
                entry: bundle.entry,
                files: bundle.files,
                buildHash: bundle.buildHash || buildHash,
                stateJSON,
                meta: {
                  ...bundle.meta,
                  ...untrack(currentMeta),
                },
              }),
              signal: fetchAc.signal,
            });
            const out = (await res.json().catch(() => null)) as Record<string, unknown> | null;
            if (myGen !== loadGen || fetchAc.signal.aborted) return;

            if (!res.ok || !out || !isAllowedRenderUrl(out.url)) {
              const msg =
                out && typeof out.error === "string" && out.error.trim()
                  ? out.error.trim()
                  : "Could not start this app right now.";
              loadedTargetKey = "";
              batch(() => {
                setLoadError(msg);
                setIframeEl(null);
                setLoading(false);
              });
              return;
            }

            loadedTargetKey = targetKey;
            batch(() => {
              setFrameUrl(out.url as string);
              setLoadError("");
              setLoading(false);
            });
          } catch (err) {
            if (myGen !== loadGen || fetchAc.signal.aborted) return;
            loadedTargetKey = "";
            batch(() => {
              setLoadError(
                err instanceof Error && err.message
                  ? err.message
                  : "Could not open this app right now.",
              );
              setIframeEl(null);
              setLoading(false);
            });
          }
        })();
      },
    ),
  );

  // Bridge #1: App data & live event channel (origin-isolated via event.source).
  // Track ONLY the primitive appId so runtimeStatus changes (stopped -> starting
  // -> running) never tear down the bridge or abort the very RPCs that woke the app.
  createEffect(
    on(currentAppId, (appId) => {
      const onMessage = (event: MessageEvent) => {
        const fw = iframeEl()?.contentWindow;
        if (!fw || event.source !== fw) return;
        const data = event.data as Record<string, unknown> | null;
        if (!data || typeof data !== "object" || typeof data.__app !== "string") return;

        if (data.__app === "ready") {
          syncAllHostState(fw);
          return;
        }

        if (data.__app === "rpcAbort" || data.__app === "rpcCancel") {
          const reqId = typeof data.reqId === "string" ? data.reqId.trim() : "";
          if (!reqId) return;
          const ac = inFlightRpcs.get(reqId);
          if (ac) {
            inFlightRpcs.delete(reqId);
            try {
              ac.abort();
            } catch {}
          }
          return;
        }

        if (data.__app === "rpc") {
          const reqId = typeof data.reqId === "string" ? data.reqId.trim() : "";
          const method = typeof data.method === "string" ? data.method.trim() : "";
          if (!reqId || !method) return;

          const existing = inFlightRpcs.get(reqId);
          if (existing) {
            try {
              existing.abort();
            } catch {}
          }
          const ac = new AbortController();
          inFlightRpcs.set(reqId, ac);

          void apps
            .callRpc(appId, method, data.payload, {
              stream: data.stream === true,
              signal: ac.signal,
              onDelta: (delta) => {
                const target = iframeEl()?.contentWindow;
                if (!target || target !== fw || ac.signal.aborted) return;
                try {
                  target.postMessage({ __app: "rpcStream", reqId, delta }, "*");
                } catch {}
              },
            })
            .then(
              (result) => {
                const target = iframeEl()?.contentWindow;
                if (!target || target !== fw || ac.signal.aborted) return;
                try {
                  target.postMessage({ __app: "rpcDone", reqId, data: result }, "*");
                } catch {}
              },
              (err) => {
                const target = iframeEl()?.contentWindow;
                if (!target || target !== fw || ac.signal.aborted) return;
                try {
                  target.postMessage(
                    {
                      __app: "rpcError",
                      reqId,
                      error: err instanceof Error ? err.message : "Action failed",
                    },
                    "*",
                  );
                } catch {}
              },
            )
            .finally(() => {
              if (inFlightRpcs.get(reqId) === ac) {
                inFlightRpcs.delete(reqId);
              }
            });
        }
      };

      window.addEventListener("message", onMessage);
      const unsubEvents = apps.subscribeApp(appId, (ev) => {
        const fw = iframeEl()?.contentWindow;
        if (!fw) return;
        try {
          fw.postMessage(
            { __app: "event", event: ev.event, data: ev.payload, payload: ev.payload, ts: ev.ts },
            "*",
          );
        } catch {}
      });

      onCleanup(() => {
        window.removeEventListener("message", onMessage);
        unsubEvents();
        abortAllRpcs();
      });
    }),
  );

  // Bridge #2: Shared theme, embedded AI, link opening & error reporting.
  createEffect(
    on(
      () => [currentAppId(), h.activeHostId()] as const,
      ([appId, hostId]) => {
        const detach = attachGuBridge(() => iframeEl()?.contentWindow, {
          canUseAi: () => Boolean(untrack(() => props.app.capabilities.ai)),
          onReady: () => {
            syncAllHostState(iframeEl()?.contentWindow);
          },
          onResize: () => {},
          onEscape: () => {
            props.onExitFullscreen?.();
          },
          onOpenLink: (url) => {
            try {
              window.open(url, "_blank", "noopener,noreferrer");
            } catch {}
          },
          onError: (message) => {
            setRuntimeError(message);
          },
          onState: (stateJSON) => {
            try {
              localStorage.setItem(`gu:app-state:${hostId}:${appId}`, stateJSON);
            } catch {}
          },
          onSendPrompt: (text) => {
            props.onRequestFix?.(text);
          },
          onPrefillPrompt: (text) => {
            props.onRequestFix?.(text);
          },
          onAiRequest: (req) => {
            const win = iframeEl()?.contentWindow;
            if (!untrack(() => props.app.capabilities.ai)) {
              postGuAiEvent(win, {
                op: "aiError",
                reqId: req.reqId,
                error: "Built-in AI is turned off in this app's permissions.",
                code: "permission_denied",
                status: 403,
              });
              return;
            }
            aiController.start(req, untrack(aiContext), (ev) => {
              postGuAiEvent(iframeEl()?.contentWindow, ev);
            });
          },
          onAiAbort: (reqId) => {
            aiController.abort(reqId);
          },
        });
        onCleanup(() => {
          detach();
          aiController.abort();
        });
      },
    ),
  );

  const reloadApp = () => {
    setRuntimeError("");
    setReloadSeq((n) => n + 1);
  };

  return (
    <div class="relative flex flex-1 min-h-0 min-w-0 flex-col bg-background">
      <Show
        when={!loadError()}
        fallback={
          <div class="flex flex-1 flex-col items-center justify-center p-6 text-center">
            <div class="max-w-md space-y-3 rounded-panel border border-border bg-surface p-6">
              <div class="mx-auto inline-flex h-10 w-10 items-center justify-center rounded-xl bg-danger-subtle text-danger">
                <Iconify icon="iconoven:alert-circle" size={18} />
              </div>
              <div class="space-y-1">
                <p class="text-sm font-medium text-fg">
                  Could not open this app
                </p>
                <p class="text-xs text-fg-secondary leading-relaxed">
                  {humanizeLoadError(loadError())}
                </p>
              </div>
              <div class="flex flex-wrap items-center justify-center gap-2 pt-1">
                <Button variant="secondary" size="xs" onClick={reloadApp}>
                  <Iconify icon="iconoven:refresh" size={12} />
                  <span>Reload app</span>
                </Button>
                <Show when={props.onRequestFix}>
                  <Button
                    variant="primary"
                    size="xs"
                    onClick={() =>
                      props.onRequestFix?.(
                        `Please inspect and fix why "${props.app.name || "this app"}" could not open.`,
                      )
                    }
                  >
                    <Iconify icon="iconoven:sparkles" size={12} />
                    <span>Ask assistant to fix</span>
                  </Button>
                </Show>
              </div>
            </div>
          </div>
        }
      >
        <Show when={loading() || !frameUrl()}>
          <div class="flex flex-1 flex-col items-center justify-center gap-2.5 text-xs text-fg-muted">
            <Spinner class="w-4 h-4 text-accent" />
            <span>Opening {props.app.name || "app"}...</span>
          </div>
        </Show>

        <Show when={frameUrl()}>
          {(url) => (
            <iframe
              ref={(el) => setIframeEl(el)}
              src={url()}
              title={props.app.name || "Personal app"}
              sandbox="allow-scripts allow-forms allow-downloads"
              referrerPolicy="no-referrer"
              onLoad={() => syncAllHostState(iframeEl()?.contentWindow)}
              class="h-full w-full flex-1 border-0 bg-background"
            />
          )}
        </Show>
      </Show>

      <Show when={runtimeError()}>
        <div
          role="alert"
          class="shrink-0 border-t border-border bg-surface px-4 py-2.5 flex flex-wrap items-center justify-between gap-2.5"
        >
          <div class="flex items-center gap-2 min-w-0">
            <Iconify icon="iconoven:alert-triangle" size={14} class="text-warning shrink-0" />
            <span class="text-xs font-medium text-fg">
              Something went wrong inside this app.
            </span>
          </div>
          <div class="flex items-center gap-2 shrink-0">
            <Button variant="secondary" size="xs" onClick={reloadApp}>
              <Iconify icon="iconoven:refresh" size={12} />
              <span>Reload app</span>
            </Button>
            <Show when={props.onRequestFix}>
              <Button
                variant="primary"
                size="xs"
                onClick={() => {
                  setRuntimeError("");
                  props.onRequestFix?.(
                    `Please fix the error inside "${props.app.name || "this app"}".`,
                  );
                }}
              >
                <Iconify icon="iconoven:sparkles" size={12} />
                <span>Ask assistant to fix</span>
              </Button>
            </Show>
          </div>
        </div>
      </Show>
    </div>
  );
}
