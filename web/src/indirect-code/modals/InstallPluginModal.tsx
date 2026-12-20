import { createEffect, createMemo, createSignal, For, onCleanup, Show } from "solid-js";
import { Icon as Iconify } from "../../components/icon";
import { Badge, Switch } from "../../ds/components/controls";
import { Button } from "../../ds/components/button";
import { Dialog } from "../../ds/components/dialog";
import { SegmentedControl } from "../../ds/components/segmented";
import { useHost, usePluginsCtx, useSession, useUI } from "../ctx";
import type { PluginInstallOutcome } from "../hooks/usePlugins";
import type { ValidationFinding } from "../types";
import { revealFormResult } from "../components/plugins/Inventory";
import { formatPluginCounts } from "../components/plugins/pluginHelpers";

type InstallSourceType = "local" | "git" | "archive";

function FindingsList(props: { findings: ValidationFinding[] }) {
  return (
    <Show when={props.findings.length > 0}>
      <div class="rounded-xl border border-border bg-surface-subtle/50 divide-y divide-border-subtle overflow-hidden">
        <For each={props.findings}>
          {(f) => (
            <div class="flex items-start gap-2 px-3 py-2 text-xs">
              <Badge
                size="sm"
                tone={
                  f.severity === "error"
                    ? "danger"
                    : f.severity === "warning"
                      ? "warning"
                      : "neutral"
                }
              >
                {f.severity === "error" ? "Error" : f.severity === "warning" ? "Warning" : "Note"}
              </Badge>
              <div class="min-w-0 flex-1 space-y-0.5">
                <p class="text-fg leading-snug">{f.message}</p>
                <Show when={f.file}>
                  <p class="font-mono text-2xs text-fg-muted truncate">{f.file}</p>
                </Show>
              </div>
            </div>
          )}
        </For>
      </div>
    </Show>
  );
}

export function InstallPluginModal() {
  const p = usePluginsCtx();
  const h = useHost();
  const s = useSession();
  const ui = useUI();

  const [sourceType, setSourceType] = createSignal<InstallSourceType>("local");
  const [sourcePath, setSourcePath] = createSignal("");
  const [scope, setScope] = createSignal<"global" | "workspace">("global");
  const [localMode, setLocalMode] = createSignal<"copy" | "link">("copy");
  const [gitRef, setGitRef] = createSignal("");
  const [gitSubpath, setGitSubpath] = createSignal("");
  const [overwrite, setOverwrite] = createSignal(false);
  const [previewing, setPreviewing] = createSignal(false);
  const [installing, setInstalling] = createSignal(false);
  const [outcome, setOutcome] = createSignal<PluginInstallOutcome | null>(null);

  let disposed = false;
  onCleanup(() => { disposed = true; });

  const open = () => p.showInstallPluginModal();
  const hostOnline = () => h.activeHost?.()?.status === "online" && h.wsOpen();
  const currentProject = () => s.currentProject?.() ?? s.activeProject?.() ?? null;
  const hasWorkspace = () => Boolean(currentProject() && !currentProject()!.protected);

  const installTarget = createMemo(() => ({
    sourceType: sourceType(),
    source: sourcePath().trim(),
    scope: scope(),
    workspacePath: scope() === "workspace" ? currentProject()?.path : undefined,
    mode: sourceType() === "local" ? localMode() : undefined,
    ref: sourceType() === "git" ? gitRef().trim() || undefined : undefined,
    subpath: sourceType() === "git" ? gitSubpath().trim() || undefined : undefined,
    overwrite: overwrite() || undefined,
  }));

  createEffect(() => {
    installTarget();
    setOutcome(null);
  });

  createEffect(() => {
    if (!open()) {
      setSourceType("local");
      setSourcePath("");
      setScope("global");
      setLocalMode("copy");
      setGitRef("");
      setGitSubpath("");
      setOverwrite(false);
      setOutcome(null);
      setPreviewing(false);
      setInstalling(false);
    }
  });

  createEffect(() => {
    if (!hasWorkspace() && scope() === "workspace") {
      setScope("global");
    }
  });

  const gitUrlInvalid = createMemo(() => {
    if (sourceType() !== "git") return false;
    const raw = sourcePath().trim();
    if (!raw) return false;
    return !/^https:\/\/\S+/i.test(raw) || raw.startsWith("-");
  });

  const canRunInstall = () =>
    hostOnline() &&
    sourcePath().trim().length > 0 &&
    !gitUrlInvalid() &&
    !previewing() &&
    !installing();

  const runPluginInstall = async (dryRun: boolean) => {
    if (!canRunInstall()) return;
    if (dryRun) setPreviewing(true);
    else setInstalling(true);
    setOutcome(null);
    try {
      const target = installTarget();
      const res = await p.installPlugin({ ...target, dryRun });
      if (disposed || !open() || target !== installTarget()) return;
      setOutcome(res);
      if (!dryRun && res.ok) {
        p.closeInstallPluginModal();
        ui.setPluginsRoute(() => ({
          tab: "plugins",
          ...(res.dir
            ? {
                pluginDir: res.dir,
                pluginScope: target.scope,
                pluginWorkspacePath: target.workspacePath,
              }
            : {}),
        }));
      }
    } finally {
      if (dryRun) setPreviewing(false);
      else setInstalling(false);
    }
  };

  return (
    <Dialog
      open={open()}
      onClose={() => { if (!installing()) p.closeInstallPluginModal(); }}
      title="Install plugin"
      description="Install a plugin from a local folder, HTTPS Git repository, or archive."
      width="max-w-xl"
      footer={
        <div class="flex flex-wrap items-center justify-end gap-2">
          <Button
            variant="ghost"
            size="sm"
            disabled={installing()}
            onClick={p.closeInstallPluginModal}
          >
            Cancel
          </Button>
          <Button
            variant="secondary"
            size="sm"
            loading={previewing()}
            disabled={!canRunInstall()}
            onClick={() => void runPluginInstall(true)}
          >
            Validate
          </Button>
          <Button
            variant="primary"
            size="sm"
            loading={installing()}
            disabled={!canRunInstall()}
            onClick={() => void runPluginInstall(false)}
          >
            Install
          </Button>
        </div>
      }
    >
      <div class="rc-inventory-form space-y-4">
        {/* Source type switcher */}
        <div class="space-y-1.5">
          <span class="block text-xs font-medium text-fg">Source</span>
          <SegmentedControl
            size="sm"
            label="Plugin install source"
            class="rc-segmented-fill"
            value={sourceType()}
            onChange={(next) => {
              setSourceType(next);
              setOutcome(null);
            }}
            options={[
              { value: "local" as const, label: "Local folder" },
              { value: "git" as const, label: "Git repository" },
              { value: "archive" as const, label: "Archive" },
            ]}
          />
        </div>

        {/* Source path / URL */}
        <div class="space-y-1">
          <label for="install-plugin-source" class="block text-xs font-medium text-fg">
            {sourceType() === "local"
              ? "Folder path"
              : sourceType() === "git"
                ? "HTTPS repository URL"
                : "Archive path (.tar.gz or .zip)"}
          </label>
          <div class="flex items-center gap-2">
            <input
              id="install-plugin-source"
              type="text"
              disabled={installing()}
              value={sourcePath()}
              onInput={(e) => {
                setSourcePath(e.currentTarget.value);
                if (outcome()) setOutcome(null);
              }}
              onKeyDown={(e) => {
                if (e.key === "Enter" && !e.isComposing && canRunInstall()) {
                  e.preventDefault();
                  void runPluginInstall(false);
                }
              }}
              placeholder={
                sourceType() === "local"
                  ? "/path/to/my-plugin"
                  : sourceType() === "git"
                    ? "https://github.com/org/my-plugin"
                    : "/path/to/my-plugin.tar.gz"
              }
              class="h-8 min-w-0 flex-1 rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none disabled:opacity-50"
            />
            <Show when={sourceType() === "local"}>
              <Button
                variant="secondary"
                size="xs"
                class="h-8 box-border shrink-0"
                disabled={!hostOnline() || installing()}
                onClick={() =>
                  p.openPluginFolderBrowser(sourcePath().trim(), (picked) => {
                    setSourcePath(picked);
                    setOutcome(null);
                  })
                }
              >
                <Iconify icon="iconoven:folder-search" size={13} />
                <span>Browse…</span>
              </Button>
            </Show>
          </div>
          <Show when={gitUrlInvalid()}>
            <p class="text-2xs text-danger">Only https:// Git URLs are allowed.</p>
          </Show>
        </div>

        {/* Git options */}
        <Show when={sourceType() === "git"}>
          <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
            <div class="space-y-1">
              <label for="install-plugin-ref" class="block text-xs font-medium text-fg">
                Branch or tag
              </label>
              <input
                id="install-plugin-ref"
                type="text"
                disabled={installing()}
                value={gitRef()}
                onInput={(e) => setGitRef(e.currentTarget.value)}
                placeholder="main or v1.0.0"
                class="h-8 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none disabled:opacity-50"
              />
            </div>
            <div class="space-y-1">
              <label for="install-plugin-subpath" class="block text-xs font-medium text-fg">
                Subdirectory
              </label>
              <input
                id="install-plugin-subpath"
                type="text"
                disabled={installing()}
                value={gitSubpath()}
                onInput={(e) => setGitSubpath(e.currentTarget.value)}
                placeholder="plugins/my-plugin"
                class="h-8 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none disabled:opacity-50"
              />
            </div>
          </div>
        </Show>

        {/* Scope & Local mode — full-width 2-column grid (zero right dead space) */}
        <Show when={hasWorkspace() || sourceType() === "local"}>
          <div
            class={`grid grid-cols-1 gap-4 items-start ${
              hasWorkspace() && sourceType() === "local" ? "sm:grid-cols-2" : ""
            }`}
          >
            <Show when={hasWorkspace()}>
              <div class="space-y-1.5 min-w-0">
                <span class="block text-xs font-medium text-fg">Scope</span>
                <SegmentedControl
                  size="sm"
                  label="Plugin install scope"
                  class="rc-segmented-fill"
                  value={scope()}
                  onChange={setScope}
                  options={[
                    { value: "global" as const, label: "Global" },
                    { value: "workspace" as const, label: "Workspace" },
                  ]}
                />
                <p
                  class="text-2xs text-fg-muted truncate"
                  data-rc-tip={scope() === "workspace" ? currentProject()!.path : undefined}
                >
                  {scope() === "workspace"
                    ? `Scoped to ${currentProject()!.name}`
                    : "Available across all projects"}
                </p>
              </div>
            </Show>

            <Show when={sourceType() === "local"}>
              <div class="space-y-1.5 min-w-0">
                <span class="block text-xs font-medium text-fg">Install mode</span>
                <SegmentedControl
                  size="sm"
                  label="Local plugin install mode"
                  class="rc-segmented-fill"
                  value={localMode()}
                  onChange={setLocalMode}
                  options={[
                    { value: "copy" as const, label: "Copy" },
                    { value: "link" as const, label: "Link (dev)" },
                  ]}
                />
                <p class="text-2xs text-fg-muted truncate">
                  {localMode() === "copy"
                    ? "Copies plugin files into storage"
                    : "Links folder directly for dev"}
                </p>
              </div>
            </Show>
          </div>
        </Show>

        {/* Clean toggle row */}
        <div class="rounded-xl border border-border-subtle bg-surface-subtle/40 px-3.5 py-2.5 flex items-center justify-between gap-3">
          <div class="min-w-0">
            <span class="block text-xs font-medium text-fg">Replace if already installed</span>
            <span class="block text-2xs text-fg-muted">
              Overwrite an existing plugin with the same directory name.
            </span>
          </div>
          <Switch
            checked={overwrite()}
            disabled={installing()}
            ariaLabel="Replace if already installed"
            onChange={setOverwrite}
          />
        </div>

        {/* Compact validation / install result */}
        <Show when={outcome()}>
          {(res) => (
            <div ref={revealFormResult} class="space-y-2 [overflow-wrap:anywhere]">
              <Show when={res().error}>
                <div
                  role="alert"
                  class="flex items-start gap-2 rounded-lg border border-danger/35 bg-surface-subtle/60 px-3 py-2 text-xs text-danger"
                >
                  <Iconify icon="iconoven:alert-circle" size={14} class="mt-0.5 shrink-0" />
                  <span class="min-w-0 flex-1">{res().error}</span>
                </div>
              </Show>
              <Show when={res().ok && res().plugin}>
                {(pl) => (
                  <div
                    role="status"
                    class="flex items-center justify-between gap-2 rounded-lg border border-success/35 bg-surface-subtle/60 px-3 py-2 text-xs"
                  >
                    <span class="inline-flex items-center gap-1.5 min-w-0">
                      <Iconify icon="iconoven:check-circle" size={14} class="shrink-0 text-success" />
                      <span class="font-medium text-fg truncate">
                        Ready: {pl().displayName || pl().name}
                      </span>
                      <Show when={pl().version}>
                        <span class="font-mono text-2xs text-fg-muted shrink-0">
                          v{pl().version}
                        </span>
                      </Show>
                    </span>
                    <Show when={formatPluginCounts(pl().counts)}>
                      <span class="text-2xs text-fg-muted tabular-nums shrink-0">
                        {formatPluginCounts(pl().counts)}
                      </span>
                    </Show>
                  </div>
                )}
              </Show>
              <FindingsList findings={res().findings} />
            </div>
          )}
        </Show>
      </div>
    </Dialog>
  );
}
