import { createEffect, createMemo, createSignal, For, Match, Show, Switch } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Alert, Badge } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { SegmentedControl } from "../../../ds/components/segmented";
import { press } from "../../../ds/motion/press";
import { usePluginsCtx, useSession, useUI } from "../../ctx";
import type { PluginInstallOutcome } from "../../hooks/usePlugins";
import type { ValidationFinding } from "../../types";
import { McpServerEditorForm } from "./McpServerEditorForm";
import { SkillEditorForm } from "./SkillEditorForm";

type InstallSourceType = "local" | "git" | "archive";

const INSTALL_SOURCE_OPTIONS: ReadonlyArray<{
  id: InstallSourceType;
  title: string;
  desc: string;
  icon: string;
}> = [
  {
    id: "local",
    title: "Local folder",
    desc: "Copy or link a plugin directory on this host.",
    icon: "lucide:folder-open",
  },
  {
    id: "git",
    title: "Git repository",
    desc: "Clone an HTTPS repository containing plugin.json.",
    icon: "lucide:git-branch",
  },
  {
    id: "archive",
    title: "Archive file",
    desc: "Install from a local .tar.gz or .zip bundle.",
    icon: "lucide:package",
  },
];

function FindingsList(props: { findings: ValidationFinding[] }) {
  return (
    <Show when={props.findings.length > 0}>
      <div class="rounded-lg border border-border bg-surface-subtle divide-y divide-border-subtle overflow-hidden">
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

export function AddPluginsTab(props: { hostOnline: () => boolean }) {
  const p = usePluginsCtx();
  const s = useSession();
  const ui = useUI();

  const currentProject = () => s.currentProject?.() ?? s.activeProject?.() ?? null;
  const hasWorkspace = () => Boolean(currentProject() && !currentProject()!.protected);

  const addKind = () => ui.pluginsRoute().addKind ?? "plugin";
  const setAddKind = (next: "plugin" | "mcp" | "skill") => {
    ui.setPluginsRoute((prev) => ({ ...prev, tab: "add", addKind: next }));
  };

  // Plugin install state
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
    props.hostOnline() &&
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
      const res = await p.installPlugin({
        sourceType: sourceType(),
        source: sourcePath().trim(),
        scope: scope(),
        workspacePath: scope() === "workspace" ? currentProject()?.path : undefined,
        mode: sourceType() === "local" ? localMode() : undefined,
        ref: sourceType() === "git" && gitRef().trim() ? gitRef().trim() : undefined,
        subpath: sourceType() === "git" && gitSubpath().trim() ? gitSubpath().trim() : undefined,
        dryRun,
        overwrite: overwrite() || undefined,
      });
      setOutcome(res);
      if (!dryRun && res.ok) {
        setSourcePath("");
        setGitRef("");
        setGitSubpath("");
        ui.setPluginsRoute((prev) => ({
          ...prev,
          tab: "plugins",
          ...(res.dir
            ? {
                pluginDir: res.dir,
                pluginScope: scope(),
                pluginWorkspacePath: scope() === "workspace" ? currentProject()?.path : undefined,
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
    <div class="space-y-4">
      <div class="flex items-center justify-between gap-2 flex-wrap">
        <SegmentedControl
          size="sm"
          label="Choose what to add"
          value={addKind()}
          onChange={setAddKind}
          options={[
            { value: "plugin" as const, label: "Install plugin" },
            { value: "mcp" as const, label: "Add MCP server" },
            { value: "skill" as const, label: "Create skill" },
          ]}
        />
      </div>

      <Switch>
        <Match when={addKind() === "mcp"}>
          <div class="rounded-panel border border-border bg-surface p-4 sm:p-5">
            <div class="mb-4">
              <h3 class="text-sm font-medium text-fg">Add standalone MCP server</h3>
              <p class="mt-0.5 text-xs text-fg-muted">
                Configure a local stdio process or remote Streamable HTTP MCP server.
              </p>
            </div>
            <McpServerEditorForm
              mode="add"
              hostOnline={props.hostOnline}
              onSaved={(name, serverId) => {
                ui.setPluginsRoute((prev) => ({
                  tab: "mcps",
                  ...(prev.addKind ? { addKind: prev.addKind } : {}),
                  mcpServerId: serverId || name,
                }));
              }}
            />
          </div>
        </Match>
        <Match when={addKind() === "skill"}>
          <div class="rounded-panel border border-border bg-surface p-4 sm:p-5">
            <div class="mb-4">
              <h3 class="text-sm font-medium text-fg">Create custom skill</h3>
              <p class="mt-0.5 text-xs text-fg-muted">
                Author a custom base mode or stackable add-on JavaScript skill module.
              </p>
            </div>
            <SkillEditorForm
              mode="create"
              hostOnline={props.hostOnline}
              onSaved={(savedName, savedStem) => {
                ui.setPluginsRoute((prev) => ({
                  tab: "skills",
                  ...(prev.addKind ? { addKind: prev.addKind } : {}),
                  skillName: savedName,
                  skillStem: savedStem,
                }));
              }}
            />
          </div>
        </Match>
        <Match when={addKind() === "plugin"}>
        <div class="rounded-panel border border-border bg-surface p-4 sm:p-5 space-y-4">
          <div>
            <h3 class="text-sm font-medium text-fg">Install native Indirect Code plugin</h3>
            <p class="mt-0.5 text-xs text-fg-muted">
              Install a plugin folder containing plugin.json, mcp_config.json, JS skills, or rules.
            </p>
          </div>

          {/* Source cards */}
          <div class="grid grid-cols-1 sm:grid-cols-3 gap-2">
            <For each={INSTALL_SOURCE_OPTIONS}>
              {(opt) => {
                const active = () => sourceType() === opt.id;
                return (
                  <button
                    type="button"
                    ref={press}
                    aria-pressed={active()}
                    onClick={() => {
                      setSourceType(opt.id);
                      setOutcome(null);
                    }}
                    class={`flex items-start gap-2.5 rounded-lg border p-3 text-left transition-colors cursor-pointer ${
                      active()
                        ? "border-accent bg-accent-subtle/40 text-fg"
                        : "border-border bg-surface hover:border-border-strong hover:bg-surface-subtle text-fg-secondary"
                    }`}
                  >
                    <Switch>
                      <Match when={opt.id === "local"}>
                        <Iconify
                          icon="lucide:folder-open"
                          size={15}
                          class={`mt-0.5 shrink-0 ${active() ? "text-accent" : "text-fg-muted"}`}
                        />
                      </Match>
                      <Match when={opt.id === "git"}>
                        <Iconify
                          icon="lucide:git-branch"
                          size={15}
                          class={`mt-0.5 shrink-0 ${active() ? "text-accent" : "text-fg-muted"}`}
                        />
                      </Match>
                      <Match when={opt.id === "archive"}>
                        <Iconify
                          icon="lucide:package"
                          size={15}
                          class={`mt-0.5 shrink-0 ${active() ? "text-accent" : "text-fg-muted"}`}
                        />
                      </Match>
                    </Switch>
                    <span class="min-w-0">
                      <span class="block text-xs font-medium text-fg">{opt.title}</span>
                      <span class="block text-2xs text-fg-muted mt-0.5 leading-snug">{opt.desc}</span>
                    </span>
                  </button>
                );
              }}
            </For>
          </div>

          {/* Source input */}
          <div class="space-y-3">
            <div class="space-y-1">
              <label class="block text-xs font-medium text-fg">
                {sourceType() === "local"
                  ? "Host folder path"
                  : sourceType() === "git"
                    ? "HTTPS Git repository URL"
                    : "Host archive path (.tar.gz or .zip)"}
              </label>
              <div class="flex items-center gap-2">
                <input
                  type="text"
                  value={sourcePath()}
                  onInput={(e) => {
                    setSourcePath(e.currentTarget.value);
                    if (outcome()) setOutcome(null);
                  }}
                  placeholder={
                    sourceType() === "local"
                      ? "/path/to/my-plugin"
                      : sourceType() === "git"
                        ? "https://github.com/org/my-indirect-plugin"
                        : "/path/to/my-plugin.tar.gz"
                  }
                  class="h-8 min-w-0 flex-1 rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                />
                <Show when={sourceType() === "local"}>
                  <Button
                    variant="secondary"
                    size="xs"
                    disabled={!props.hostOnline()}
                    onClick={() =>
                      p.openPluginFolderBrowser(sourcePath().trim(), (picked) => {
                        setSourcePath(picked);
                        setOutcome(null);
                      })
                    }
                  >
                    <Iconify icon="lucide:folder-search" size={13} />
                    <span>Browse…</span>
                  </Button>
                </Show>
              </div>
              <Show when={gitUrlInvalid()}>
                <p class="text-2xs text-danger">
                  Only https:// Git URLs are allowed.
                </p>
              </Show>
            </div>

            <Show when={sourceType() === "git"}>
              <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
                <div class="space-y-1">
                  <label class="block text-2xs font-medium text-fg">Branch or tag (optional)</label>
                  <input
                    type="text"
                    value={gitRef()}
                    onInput={(e) => setGitRef(e.currentTarget.value)}
                    placeholder="main or v1.0.0"
                    class="h-7 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                  />
                </div>
                <div class="space-y-1">
                  <label class="block text-2xs font-medium text-fg">Subdirectory (optional)</label>
                  <input
                    type="text"
                    value={gitSubpath()}
                    onInput={(e) => setGitSubpath(e.currentTarget.value)}
                    placeholder="plugins/my-plugin"
                    class="h-7 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                  />
                </div>
              </div>
            </Show>

            <div class="flex items-center justify-between gap-3 flex-wrap pt-1">
              <div class="flex items-center gap-3 flex-wrap">
                <Show when={hasWorkspace()}>
                  <div class="flex items-center gap-2">
                    <span class="text-2xs text-fg-muted">Scope</span>
                    <SegmentedControl
                      size="sm"
                      label="Plugin install scope"
                      value={scope()}
                      onChange={setScope}
                      options={[
                        { value: "global" as const, label: "Global" },
                        { value: "workspace" as const, label: `Workspace (${currentProject()!.name})` },
                      ]}
                    />
                  </div>
                </Show>

                <Show when={sourceType() === "local"}>
                  <div class="flex items-center gap-2">
                    <span class="text-2xs text-fg-muted">Mode</span>
                    <SegmentedControl
                      size="sm"
                      label="Local plugin install mode"
                      value={localMode()}
                      onChange={setLocalMode}
                      options={[
                        { value: "copy" as const, label: "Copy" },
                        { value: "link" as const, label: "Link (dev)" },
                      ]}
                    />
                  </div>
                </Show>
              </div>

              <label class="inline-flex items-center gap-1.5 text-2xs text-fg-secondary cursor-pointer">
                <input
                  type="checkbox"
                  checked={overwrite()}
                  onChange={(e) => setOverwrite(e.currentTarget.checked)}
                  class="rounded border-border-strong accent-accent"
                />
                <span>Replace if already installed</span>
              </label>
            </div>
          </div>

          {/* Preview / validation output */}
          <Show when={outcome()}>
            {(res) => (
              <div class="space-y-2.5 pt-1">
                <Show when={res().error}>
                  <Alert tone="danger" title="Validation or install failed">
                    <span class="text-xs">{res().error}</span>
                  </Alert>
                </Show>
                <Show when={res().ok && res().plugin}>
                  {(pl) => (
                    <Alert tone="success" title={`Ready to install: ${pl().displayName || pl().name}`}>
                      <div class="mt-1 flex items-center gap-2 flex-wrap text-2xs text-fg-secondary">
                        <Show when={pl().version}>
                          <span class="font-mono">v{pl().version}</span>
                        </Show>
                        <span>· {pl().counts.mcps} MCP</span>
                        <span>· {pl().counts.skills} skills</span>
                        <span>· {pl().counts.rules} rules</span>
                        <span>· {pl().counts.hooks} hooks</span>
                      </div>
                    </Alert>
                  )}
                </Show>
                <FindingsList findings={res().findings} />
              </div>
            )}
          </Show>

          <div class="flex items-center justify-end gap-2 pt-2 border-t border-border-subtle">
            <Button
              variant="secondary"
              size="sm"
              loading={previewing()}
              disabled={!canRunInstall()}
              onClick={() => void runPluginInstall(true)}
            >
              Validate preview
            </Button>
            <Button
              variant="primary"
              size="sm"
              loading={installing()}
              disabled={!canRunInstall()}
              onClick={() => void runPluginInstall(false)}
            >
              Install plugin
            </Button>
          </div>
        </div>
        </Match>
      </Switch>
    </div>
  );
}
