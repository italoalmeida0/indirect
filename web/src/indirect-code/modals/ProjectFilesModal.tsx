import { createEffect, createMemo, createSignal, For, Show } from "solid-js";
import { press } from "../../ds/motion/press";
import { Btn, Kbd, Modal } from "../../ui";
import { Icon as Iconify } from "../../components/icon";
import type { ProjectFileEntry } from "../daemon-protocol";
import { useModal } from "../ctx";

function formatFileSize(bytes?: number): string {
  if (typeof bytes !== "number" || !Number.isFinite(bytes) || bytes < 0) return "";
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) {
    const kb = bytes / 1024;
    return `${kb >= 10 ? Math.round(kb) : kb.toFixed(1)} KB`;
  }
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

function formatModTime(ms?: number): string {
  if (typeof ms !== "number" || !Number.isFinite(ms) || ms <= 0) return "";
  const delta = Date.now() - ms;
  if (delta < 60_000) return "just now";
  if (delta < 3_600_000) return `${Math.floor(delta / 60_000)}m ago`;
  if (delta < 86_400_000) return `${Math.floor(delta / 3_600_000)}h ago`;
  if (delta < 7 * 86_400_000) return `${Math.floor(delta / 86_400_000)}d ago`;
  try {
    return new Date(ms).toLocaleDateString(undefined, { month: "short", day: "numeric" });
  } catch {
    return "";
  }
}

function entryIconMeta(entry: ProjectFileEntry): { icon: string; toneClass: string } {
  if (entry.isDir) {
    return { icon: "iconoven:folder", toneClass: "text-accent/85" };
  }
  switch (entry.kind) {
    case "markdown":
      return { icon: "iconoven:file-text", toneClass: "text-info" };
    case "code":
      return { icon: "iconoven:file-code", toneClass: "text-accent" };
    case "text":
      return { icon: "iconoven:file-text", toneClass: "text-fg-secondary" };
    case "image":
      return { icon: "iconoven:image", toneClass: "text-tone-violet" };
    case "pdf":
      return { icon: "iconoven:file-text", toneClass: "text-danger" };
    case "video":
      return { icon: "iconoven:film", toneClass: "text-tone-orchid" };
    case "audio":
      return { icon: "iconoven:music", toneClass: "text-tone-teal" };
    default:
      return { icon: "iconoven:file", toneClass: "text-fg-muted" };
  }
}

export function ProjectFilesModal() {
  const m = useModal();
  const [filter, setFilter] = createSignal("");
  let listEl: HTMLDivElement | undefined;
  let filterInputEl: HTMLInputElement | undefined;

  // Reset folder filter whenever directory or modal open state changes
  createEffect(() => {
    void m.projectFilesRelPath();
    void m.showProjectFilesModal();
    setFilter("");
  });

  const closeModal = () => {
    m.closeProjectFiles();
  };

  const isVirtualSessionRoot = (name: string) =>
    name === "$BRAIN_DIR" || name === "$SWARM_SCRATCH";

  const canGoParent = createMemo(
    () =>
      !m.projectFilesLoading() &&
      Boolean(m.projectFilesParent()) &&
      (m.projectFilesRootName() === "pdf_cache" || Boolean(m.projectFilesRelPath().trim())),
  );

  const breadcrumbs = createMemo(() => {
    const rootLabel = m.projectFilesRootName() || "Project";
    const rootPath = m.projectFilesRoot() || "";
    const rel = m.projectFilesRelPath().replace(/\\/g, "/").replace(/^\/+|\/+$/g, "");
    const virtualRoot = isVirtualSessionRoot(rootLabel);
    const isPdfCache = rootLabel === "pdf_cache";

    const items: Array<{ label: string; relPath: string; tip: string }> = [
      {
        label: rootLabel,
        relPath: virtualRoot ? rootLabel : isPdfCache ? rootPath : "",
        tip: rootPath || rootLabel,
      },
    ];
    if (virtualRoot && (rel === rootLabel || rel.startsWith(`${rootLabel}/`))) {
      const subRel = rel === rootLabel ? "" : rel.slice(rootLabel.length + 1);
      if (subRel) {
        const parts = subRel.split("/").filter(Boolean);
        let acc = rootLabel;
        for (const part of parts) {
          acc = `${acc}/${part}`;
          items.push({
            label: part,
            relPath: acc,
            tip: acc,
          });
        }
      }
    } else if (isPdfCache && rootPath) {
      let subRel = rel;
      if (subRel === "pdf_cache") {
        subRel = "";
      } else if (subRel.startsWith("pdf_cache/")) {
        subRel = subRel.slice("pdf_cache/".length);
      } else if (!subRel) {
        const normRoot = rootPath.replace(/\\/g, "/").replace(/\/+$/, "");
        const normCur = m.projectFilesPath().replace(/\\/g, "/").replace(/\/+$/, "");
        if (normRoot && normCur.startsWith(`${normRoot}/`)) {
          subRel = normCur.slice(normRoot.length + 1);
        }
      }
      if (subRel) {
        const sep = rootPath.includes("\\") ? "\\" : "/";
        const baseRoot = rootPath.replace(/[\\/]+$/, "");
        const parts = subRel.split("/").filter(Boolean);
        let accPath = baseRoot;
        let accTip = rootLabel;
        for (const part of parts) {
          accPath = `${accPath}${sep}${part}`;
          accTip = `${accTip}/${part}`;
          items.push({
            label: part,
            relPath: accPath,
            tip: accTip,
          });
        }
      }
    } else if (rel) {
      const parts = rel.split("/").filter(Boolean);
      let acc = "";
      for (const part of parts) {
        acc = acc ? `${acc}/${part}` : part;
        items.push({
          label: part,
          relPath: acc,
          tip: `${rootLabel}/${acc}`,
        });
      }
    }
    const maxCrumbs = 6;
    if (items.length <= maxCrumbs) {
      return { items, truncated: false };
    }
    return {
      items: [items[0]!, ...items.slice(-(maxCrumbs - 1))],
      truncated: true,
    };
  });

  const filteredEntries = createMemo(() => {
    const all = m.projectFilesEntries();
    const q = filter().trim().toLowerCase();
    if (!q) return all;
    return all.filter((entry) => entry.name.toLowerCase().includes(q));
  });

  const countLabel = createMemo(() => {
    const list = filteredEntries();
    let dirs = 0;
    let files = 0;
    for (const item of list) {
      if (item.isDir) dirs++;
      else files++;
    }
    if (dirs > 0 && files > 0) {
      return `${dirs} ${dirs === 1 ? "folder" : "folders"} · ${files} ${files === 1 ? "file" : "files"}`;
    }
    return `${list.length} ${list.length === 1 ? "item" : "items"}`;
  });

  const handleListKeyDown = (e: KeyboardEvent) => {
    const container = listEl;
    if (!container) return;
    const items = Array.from(
      container.querySelectorAll<HTMLButtonElement>("button[data-project-entry]:not(:disabled)"),
    );

    if (e.key === "Backspace" || e.key === "ArrowLeft") {
      if (canGoParent()) {
        e.preventDefault();
        m.goProjectFilesParent();
      }
      return;
    }

    if (!items.length) return;
    const cur = items.indexOf(document.activeElement as HTMLButtonElement);

    if (e.key === "ArrowRight") {
      const focused = items[cur];
      const idxAttr = focused?.dataset.entryIndex;
      if (idxAttr != null) {
        const entry = filteredEntries()[Number(idxAttr)];
        if (entry) {
          e.preventDefault();
          m.openProjectFileEntry(entry);
        }
      }
      return;
    }

    if (
      e.key !== "ArrowDown" &&
      e.key !== "ArrowUp" &&
      e.key !== "Home" &&
      e.key !== "End"
    ) {
      return;
    }

    e.preventDefault();
    const next =
      e.key === "Home"
        ? 0
        : e.key === "End"
          ? items.length - 1
          : e.key === "ArrowDown"
            ? (cur + 1) % items.length
            : cur <= 0
              ? items.length - 1
              : cur - 1;
    items[next]?.focus();
  };

  return (
    <Modal
      open={m.showProjectFilesModal()}
      onClose={closeModal}
      title={m.projectFilesRootName() ? `${m.projectFilesRootName()} files` : "Project files"}
      width="max-w-3xl"
      chromeless
    >
      <div data-project-files-modal class="flex flex-col overflow-hidden bg-surface">
        {/* Top Navigation, Project-Confined Breadcrumbs & Controls */}
        <div class="flex items-center gap-1 border-b border-border-subtle bg-surface-subtle/60 px-4 py-2.5">
          <button
            type="button"
            disabled={!canGoParent()}
            ref={press}
            onClick={() => m.goProjectFilesParent()}
            data-rc-tip="Parent folder"
            aria-label="Parent folder"
            class="ui-icon-button h-7 w-7 shrink-0 rounded-lg"
          >
            <Iconify icon="iconoven:arrow-up" size={14} />
          </button>

          <button
            type="button"
            disabled={m.projectFilesLoading()}
            ref={press}
            onClick={() => m.goProjectFilesRoot()}
            data-rc-tip="Project root"
            aria-label="Project root"
            class="ui-icon-button h-7 w-7 shrink-0 rounded-lg"
          >
            <Iconify icon="iconoven:folder-tree" size={14} />
          </button>

          <span class="mx-1 h-3.5 w-px shrink-0 bg-border-subtle" aria-hidden="true" />

          {/* Interactive Breadcrumb Trail */}
          <div class="flex min-w-0 flex-1 items-center gap-0.5 overflow-x-auto [scrollbar-width:none] [&::-webkit-scrollbar]:hidden">
            <For each={breadcrumbs().items}>
              {(crumb, idx) => {
                const isLeaf = () => idx() === breadcrumbs().items.length - 1;
                return (
                  <>
                    <Show when={idx() > 0}>
                      <span
                        class="text-fg-muted/50 text-xs select-none shrink-0"
                        aria-hidden="true"
                      >
                        /
                      </span>
                    </Show>
                    <Show when={idx() === 1 && breadcrumbs().truncated}>
                      <span
                        class="shrink-0 px-1 font-mono text-xs text-fg-muted select-none"
                        aria-hidden="true"
                      >
                        …
                      </span>
                      <span
                        class="text-fg-muted/50 text-xs select-none shrink-0"
                        aria-hidden="true"
                      >
                        /
                      </span>
                    </Show>
                    <button
                      type="button"
                      data-rc-tip={crumb.tip}
                      ref={press}
                      onClick={() => m.navigateProjectDir(crumb.relPath)}
                      class={`max-w-44 shrink-0 truncate rounded-md px-2 py-1 font-mono text-xs transition-colors cursor-pointer ${
                        isLeaf()
                          ? "bg-surface-muted text-fg font-medium"
                          : "text-fg-secondary hover:bg-surface-muted hover:text-fg"
                      }`}
                    >
                      {crumb.label}
                    </button>
                  </>
                );
              }}
            </For>
          </div>

          <Show when={!m.projectFilesLoading()}>
            <span class="hidden sm:inline shrink-0 px-1.5 text-2xs text-fg-muted tabular-nums">
              {countLabel()}
            </span>
          </Show>

          <button
            type="button"
            ref={press}
            aria-pressed={m.projectFilesShowHidden()}
            onClick={() => m.toggleProjectFilesHidden()}
            data-project-hidden-toggle
            data-rc-tip={m.projectFilesShowHidden() ? "Hide dotfiles" : "Show hidden files"}
            aria-label={m.projectFilesShowHidden() ? "Hide dotfiles" : "Show hidden files"}
            class={`ui-icon-button h-7 w-7 shrink-0 rounded-lg ${
              m.projectFilesShowHidden() ? "bg-accent-subtle text-accent" : ""
            }`}
          >
            <Iconify
              icon={m.projectFilesShowHidden() ? "iconoven:eye" : "iconoven:eye-off"}
              size={14}
            />
          </button>

          <button
            type="button"
            aria-label="Close"
            data-rc-tip="Close"
            ref={press}
            onClick={closeModal}
            class="ui-icon-button h-7 w-7 shrink-0 rounded-lg"
          >
            <Iconify icon="iconoven:close" size={15} />
          </button>
        </div>

        {/* Instant Folder Filter Bar */}
        <div class="flex items-center gap-2 border-b border-border-subtle bg-surface/50 px-4 py-2 focus-within:bg-surface transition-colors">
          <Iconify icon="iconoven:search" size={14} class="shrink-0 text-fg-muted" />
          <input
            ref={filterInputEl}
            type="text"
            aria-label="Filter files in this folder"
            placeholder="Filter files in this folder…"
            value={filter()}
            onInput={(e) => setFilter(e.currentTarget.value)}
            onKeyDown={(e) => {
              if (e.key === "ArrowDown") {
                const first = listEl?.querySelector<HTMLButtonElement>(
                  "button[data-project-entry]:not(:disabled)",
                );
                if (first) {
                  e.preventDefault();
                  first.focus();
                }
              } else if (e.key === "Escape" && filter()) {
                e.stopPropagation();
                setFilter("");
              }
            }}
            class="min-w-0 flex-1 bg-transparent py-0.5 text-xs text-fg placeholder:text-fg-muted outline-none"
          />
          <Show when={filter()}>
            <button
              type="button"
              ref={press}
              onClick={() => {
                setFilter("");
                filterInputEl?.focus();
              }}
              data-rc-tip="Clear filter"
              aria-label="Clear filter"
              class="ui-icon-button h-6 w-6 shrink-0 rounded-md"
            >
              <Iconify icon="iconoven:close" size={12} />
            </button>
          </Show>
        </div>

        {/* Error Banner */}
        <Show when={m.projectFilesError()}>
          <div
            role="alert"
            class="flex items-center gap-2 border-b border-danger/25 bg-danger-subtle px-4 py-2 text-xs text-danger"
          >
            <Iconify icon="iconoven:alert-circle" size={14} class="shrink-0" />
            <span class="min-w-0 flex-1 break-words">{m.projectFilesError()}</span>
          </div>
        </Show>

        {/* Directory & File Entries List */}
        <div
          ref={listEl}
          role="group"
          aria-label="Project files and folders"
          onKeyDown={handleListKeyDown}
          class="h-[min(60vh,30rem)] min-h-56 overflow-y-auto p-2 space-y-0.5"
        >
          <Show
            when={!m.projectFilesLoading()}
            fallback={
              <div class="flex h-full items-center justify-center gap-2 text-xs text-fg-muted">
                <span class="ui-spinner w-3.5 h-3.5 text-accent" aria-hidden="true" />
                <span>Reading folder…</span>
              </div>
            }
          >
            <For
              each={filteredEntries()}
              fallback={
                <Show when={!m.projectFilesError()}>
                  <div class="flex h-full flex-col items-center justify-center px-4 py-8 text-center text-xs text-fg-muted">
                    <Iconify icon="iconoven:folder-open" size={20} class="mb-2 text-fg-muted" />
                    <p class="font-medium text-fg-secondary">
                      {filter().trim() ? "No matching files or folders" : "This folder is empty"}
                    </p>
                    <p class="mt-0.5 text-2xs text-fg-muted">
                      {filter().trim()
                        ? "Try a different filter term or clear the search."
                        : m.projectFilesShowHidden()
                          ? "There are no entries in this directory."
                          : "Toggle hidden files to check for dotfiles."}
                    </p>
                  </div>
                </Show>
              }
            >
              {(entry, idx) => {
                const iconSpec = () => entryIconMeta(entry);
                const sizeText = () => (!entry.isDir ? formatFileSize(entry.size) : "");
                const modText = () => (!entry.isDir ? formatModTime(entry.modTimeMs) : "");
                const isProtected = () => Boolean(entry.protected && !entry.isDir);

                return (
                  <button
                    type="button"
                    data-project-entry=""
                    data-entry-kind={entry.kind}
                    data-entry-index={idx()}
                    data-entry-protected={isProtected() ? "true" : undefined}
                    data-rc-tip={
                      isProtected() ? "Protected file — cannot be previewed" : undefined
                    }
                    disabled={isProtected()}
                    ref={press}
                    onClick={() => m.openProjectFileEntry(entry)}
                    class={`flex w-full items-center justify-between gap-3 rounded-lg px-2.5 py-1.5 text-left transition-colors group ${
                      isProtected()
                        ? "text-fg-muted opacity-60 cursor-not-allowed"
                        : "text-fg-secondary hover:bg-surface-muted/75 hover:text-fg cursor-pointer"
                    }`}
                  >
                    <span class="flex min-w-0 flex-1 items-center gap-2.5">
                      <Iconify
                        icon={iconSpec().icon}
                        size={14}
                        class={`shrink-0 ${isProtected() ? "text-fg-muted" : iconSpec().toneClass}`}
                      />
                      <span
                        class={`truncate font-mono text-xs ${
                          entry.isDir ? "font-medium text-fg" : ""
                        }`}
                      >
                        {entry.name}
                      </span>
                    </span>

                    <span class="flex items-center gap-3 shrink-0 text-2xs text-fg-muted tabular-nums">
                      <Show when={isProtected()}>
                        <Iconify
                          icon="iconoven:lock"
                          size={12}
                          class="shrink-0 text-fg-muted"
                        />
                      </Show>
                      <Show when={!entry.isDir && sizeText()}>
                        <span class="font-mono">{sizeText()}</span>
                      </Show>
                      <Show when={!entry.isDir && modText()}>
                        <span class="hidden sm:inline min-w-14 text-right">{modText()}</span>
                      </Show>
                      <Show when={entry.isDir}>
                        <Iconify
                          icon="iconoven:chevron-right"
                          size={14}
                          class="shrink-0 text-fg-muted/70 group-hover:text-fg transition-colors"
                        />
                      </Show>
                    </span>
                  </button>
                );
              }}
            </For>

            <Show when={m.projectFilesTruncated()}>
              <div
                data-project-files-truncated
                class="mt-2 rounded-lg border border-border-subtle bg-surface-subtle/60 px-3 py-2 text-center text-2xs text-fg-muted"
              >
                Showing first 2,000 items in this folder
              </div>
            </Show>
          </Show>
        </div>

        {/* Clean Footer */}
        <div class="flex items-center justify-between gap-3 border-t border-border-subtle bg-surface-subtle/60 px-4 py-2.5">
          <div class="flex items-center gap-3 min-w-0">
            <span class="inline-flex items-center gap-1 rounded-md border border-border-subtle bg-surface px-2 py-0.5 text-2xs font-medium text-fg-muted select-none">
              <Iconify icon="iconoven:eye" size={11} class="text-fg-muted" />
              <span>Read-only</span>
            </span>
            <span class="hidden sm:inline-flex items-center gap-1.5 text-2xs text-fg-muted select-none">
              <Kbd>↑↓</Kbd>
              <span>navigate</span>
              <span class="text-border-strong" aria-hidden="true">·</span>
              <Kbd>Enter</Kbd>
              <span>open</span>
              <span class="text-border-strong" aria-hidden="true">·</span>
              <Kbd>Backspace</Kbd>
              <span>parent</span>
            </span>
          </div>
          <Btn variant="outline" size="sm" onClick={closeModal}>
            Close
          </Btn>
        </div>
      </div>
    </Modal>
  );
}
