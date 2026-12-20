import { createEffect, createSignal, on, onCleanup } from "solid-js";
import type {
  DaemonCommand,
  ProjectFileEntry,
  ProjectFilesEvent,
} from "../daemon-protocol";
import type { SessionFileOpenRequest } from "../utils/sessionFileLoader";

export interface OpenProjectFilesOptions {
  projectId?: string;
  sessionId?: string;
  rootName?: string;
  rootPath?: string;
  initialPath?: string;
}

export function createProjectFiles(opts: {
  send: (payload: DaemonCommand) => void;
  isOpen: () => boolean;
  isHostOnline: () => boolean;
  getHostId: () => string;
  getProjectId: () => string | undefined;
  getSessionId: () => string | undefined;
  getProjectName: () => string | undefined;
  getProjectPath: () => string | undefined;
  openFile: (req: SessionFileOpenRequest) => void;
}) {
  const [showProjectFilesModal, setShowProjectFilesModal] = createSignal(false);
  const [loading, setLoading] = createSignal(false);
  const [error, setError] = createSignal("");
  const [root, setRoot] = createSignal("");
  const [rootName, setRootName] = createSignal("");
  const [currentPath, setCurrentPath] = createSignal("");
  const [relPath, setRelPath] = createSignal("");
  const [parent, setParent] = createSignal("");
  const [entries, setEntries] = createSignal<ProjectFileEntry[]>([]);
  const [truncated, setTruncated] = createSignal(false);
  const [showHidden, setShowHidden] = createSignal(false);
  const [navStack, setNavStack] = createSignal<string[]>([]);

  let activeProjectId: string | undefined;
  let activeSessionId: string | undefined;
  let activeRequestId = "";
  let pendingPrevRelPath: string | null = null;
  let requestTimer: ReturnType<typeof setTimeout> | undefined;

  function clearRequestTimer() {
    if (requestTimer !== undefined) {
      clearTimeout(requestTimer);
      requestTimer = undefined;
    }
  }

  function revertPendingNav() {
    if (pendingPrevRelPath !== null) {
      const expected = pendingPrevRelPath;
      pendingPrevRelPath = null;
      setNavStack((stack) =>
        stack.length > 0 && stack[stack.length - 1] === expected
          ? stack.slice(0, -1)
          : stack,
      );
    }
  }

  function requestDir(targetRelOrAbsPath: string, hidden = showHidden()): boolean {
    clearRequestTimer();
    if (!opts.isOpen() || !opts.isHostOnline()) {
      setLoading(false);
      setError("Connect this host to browse project files.");
      return false;
    }
    setLoading(true);
    setError("");
    activeRequestId =
      typeof crypto !== "undefined" && typeof crypto.randomUUID === "function"
        ? crypto.randomUUID()
        : `pfiles_${Date.now()}_${Math.random().toString(36).slice(2)}`;

    const reqId = activeRequestId;
    requestTimer = setTimeout(() => {
      if (activeRequestId !== reqId) return;
      activeRequestId = "";
      revertPendingNav();
      setLoading(false);
      setError("Timed out reading project directory.");
    }, 20_000);

    opts.send({
      type: "browse_project_files",
      requestId: reqId,
      ...(activeProjectId ? { projectId: activeProjectId } : {}),
      ...(activeSessionId ? { sessionId: activeSessionId } : {}),
      ...(targetRelOrAbsPath ? { path: targetRelOrAbsPath } : {}),
      showHidden: hidden,
    });
    return true;
  }

  function openProjectFiles(openOpts?: OpenProjectFilesOptions) {
    activeProjectId = openOpts?.projectId ?? opts.getProjectId() ?? undefined;
    activeSessionId = openOpts?.sessionId ?? (opts.getSessionId() || undefined);
    const seedName = openOpts?.rootName ?? opts.getProjectName() ?? "Project";
    const seedRoot = openOpts?.rootPath ?? opts.getProjectPath() ?? "";

    setNavStack([]);
    pendingPrevRelPath = null;
    setRootName(seedName);
    setRoot(seedRoot);
    setCurrentPath(seedRoot);
    setRelPath("");
    setParent("");
    setEntries([]);
    setTruncated(false);
    setError("");
    setShowProjectFilesModal(true);
    requestDir(openOpts?.initialPath || "", showHidden());
  }

  function closeProjectFiles() {
    clearRequestTimer();
    activeRequestId = "";
    pendingPrevRelPath = null;
    setLoading(false);
    setNavStack([]);
    setShowProjectFilesModal(false);
  }

  function isVirtualSessionRoot(name: string): boolean {
    return name === "$BRAIN_DIR" || name === "$SWARM_SCRATCH";
  }

  function normalizeNavTarget(targetPath: string): string {
    const trimmed = (targetPath || "").trim();
    if (!trimmed) return "";
    if (trimmed.startsWith("/")) {
      const stripped = trimmed.replace(/\/+$/, "");
      return stripped || "/";
    }
    if (/^[a-zA-Z]:[\\/]/.test(trimmed)) {
      return trimmed.length <= 3 ? trimmed : trimmed.replace(/[\\/]+$/, "");
    }
    return trimmed.replace(/^\/+|\/+$/g, "");
  }

  function currentNavTarget(): string {
    const rn = rootName();
    if (rn === "pdf_cache") {
      return normalizeNavTarget(currentPath() || root());
    }
    if (isVirtualSessionRoot(rn)) {
      return relPath() || rn;
    }
    return relPath();
  }

  function navigateDir(targetPath: string) {
    const normalized = normalizeNavTarget(targetPath);
    const cur = currentNavTarget();
    if (normalized === cur) {
      requestDir(normalized);
      return;
    }
    const ok = requestDir(normalized);
    if (ok && pendingPrevRelPath === null) {
      pendingPrevRelPath = cur;
      setNavStack((stack) => [...stack, cur]);
    }
  }

  function stepBackFolder(): boolean {
    const stack = navStack();
    if (stack.length === 0) return false;
    const prev = stack[stack.length - 1]!;
    pendingPrevRelPath = null;
    setNavStack(stack.slice(0, -1));
    requestDir(prev);
    return true;
  }

  function goParent() {
    const p = parent();
    const rn = rootName();
    if (rn === "pdf_cache") {
      if (p) {
        const target = normalizeNavTarget(p);
        const stack = navStack();
        if (stack.length > 0 && stack[stack.length - 1] === target) {
          stepBackFolder();
          return;
        }
        pendingPrevRelPath = null;
        requestDir(target);
      } else if (root()) {
        goRoot();
      }
      return;
    }
    const curRel = relPath();
    if (isVirtualSessionRoot(rn)) {
      if (!p || curRel === rn) return;
      const parentRel = curRel.includes("/")
        ? curRel.slice(0, curRel.lastIndexOf("/"))
        : rn;
      const stack = navStack();
      if (stack.length > 0 && stack[stack.length - 1] === parentRel) {
        stepBackFolder();
        return;
      }
      pendingPrevRelPath = null;
      requestDir(parentRel);
      return;
    }
    if (!curRel && !p) return;
    const parentRel = curRel.includes("/")
      ? curRel.slice(0, curRel.lastIndexOf("/"))
      : "";
    const stack = navStack();
    if (stack.length > 0 && stack[stack.length - 1] === parentRel) {
      stepBackFolder();
      return;
    }
    pendingPrevRelPath = null;
    requestDir(parentRel);
  }

  function goRoot() {
    const rn = rootName();
    if (isVirtualSessionRoot(rn)) {
      if (relPath() === rn) {
        requestDir(rn);
        return;
      }
      navigateDir(rn);
      return;
    }
    if (rn === "pdf_cache") {
      const r = normalizeNavTarget(root());
      if (r) {
        if (normalizeNavTarget(currentPath()) === r) {
          requestDir(r);
          return;
        }
        navigateDir(r);
        return;
      }
    }
    if (!relPath()) {
      requestDir("");
      return;
    }
    navigateDir("");
  }

  function toggleHidden() {
    const next = !showHidden();
    setShowHidden(next);
    if (showProjectFilesModal()) {
      requestDir(currentNavTarget(), next);
    }
  }

  function openEntry(entry: ProjectFileEntry) {
    const entryTarget = entry.relPath || entry.path;
    if (entry.isDir) {
      navigateDir(entryTarget);
      return;
    }
    if (entry.protected) return;
    opts.openFile({
      path: entryTarget,
      name: entry.name,
      relPath: entry.relPath || entry.name,
      sessionId: activeSessionId,
      projectId: activeProjectId,
      kindHint: entry.kind === "dir" ? undefined : entry.kind,
      sizeHint: entry.size,
      modTimeMsHint: entry.modTimeMs,
    });
  }

  function noteProjectFiles(msg: ProjectFilesEvent): boolean {
    if (!msg.requestId || msg.requestId !== activeRequestId) return false;
    clearRequestTimer();
    activeRequestId = "";
    setLoading(false);
    if (msg.error) {
      revertPendingNav();
      setError(msg.error);
      return true;
    }
    const nextRel = (msg.relPath || "").replace(/\\/g, "/").replace(/^\/+|\/+$/g, "");
    const nextRootName =
      typeof msg.rootName === "string" && msg.rootName ? msg.rootName : rootName();
    const nextPath = typeof msg.path === "string" ? msg.path : currentPath();
    const nextRoot = typeof msg.root === "string" ? msg.root : root();
    const nextNavKey =
      nextRootName === "pdf_cache"
        ? normalizeNavTarget(nextPath || nextRoot)
        : isVirtualSessionRoot(nextRootName)
          ? nextRel || nextRootName
          : nextRel;
    if (pendingPrevRelPath !== null) {
      pendingPrevRelPath = null;
      setNavStack((stack) =>
        stack.length > 0 && stack[stack.length - 1] === nextNavKey
          ? stack.slice(0, -1)
          : stack,
      );
    }
    if (typeof msg.root === "string") setRoot(msg.root);
    if (typeof msg.rootName === "string" && msg.rootName) setRootName(msg.rootName);
    if (typeof msg.path === "string") setCurrentPath(msg.path);
    setRelPath(nextRel);
    setParent(typeof msg.parent === "string" ? msg.parent : "");
    setEntries(Array.isArray(msg.entries) ? msg.entries : []);
    setTruncated(Boolean(msg.truncated));
    setError("");
    return true;
  }

  function isProjectFilesRequest(requestId: string | undefined): boolean {
    return Boolean(requestId && requestId === activeRequestId);
  }

  function failProjectFiles(requestId: string | undefined, message: string): boolean {
    if (!activeRequestId) return false;
    if (requestId && requestId !== activeRequestId) return false;
    clearRequestTimer();
    activeRequestId = "";
    revertPendingNav();
    setLoading(false);
    setError(message || "Could not browse project files.");
    return true;
  }

  function onDisconnected() {
    clearRequestTimer();
    if (activeRequestId) {
      activeRequestId = "";
      revertPendingNav();
      setLoading(false);
      setError("Host disconnected. Reconnect to browse project files.");
    }
  }

  // Close explorer cleanly when switching hosts
  createEffect(
    on(opts.getHostId, () => {
      closeProjectFiles();
    }, { defer: true }),
  );

  onCleanup(() => {
    clearRequestTimer();
  });

  return {
    showProjectFilesModal,
    openProjectFiles,
    closeProjectFiles,
    projectFilesLoading: loading,
    projectFilesError: error,
    projectFilesRoot: root,
    projectFilesRootName: rootName,
    projectFilesPath: currentPath,
    projectFilesRelPath: relPath,
    projectFilesParent: parent,
    projectFilesEntries: entries,
    projectFilesTruncated: truncated,
    projectFilesShowHidden: showHidden,
    projectFilesNavStack: navStack,
    navigateProjectDir: navigateDir,
    stepBackProjectFilesFolder: stepBackFolder,
    goProjectFilesParent: goParent,
    goProjectFilesRoot: goRoot,
    toggleProjectFilesHidden: toggleHidden,
    openProjectFileEntry: openEntry,
    noteProjectFiles,
    isProjectFilesRequest,
    failProjectFiles,
    onProjectFilesDisconnected: onDisconnected,
  };
}

export type ProjectFilesDomain = ReturnType<typeof createProjectFiles>;
