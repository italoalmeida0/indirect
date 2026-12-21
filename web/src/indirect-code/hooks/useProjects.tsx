import type { DaemonCommand } from "../daemon-protocol";
import { createEffect, createMemo, createSignal, onCleanup } from "solid-js";
import { projectForDirectory, compareSessions, sameRemotePath } from "../paths";
import type { Project, SessionSummary } from "../types";
import type { FoldersEvent, ProjectCreatedEvent, SearchResultsEvent } from "../daemon-protocol";

/** Projects, session list, selection/bulk, rename and search (extracted
 * verbatim from RemoteCodePage — collaborators via params). */
export function createProjects(opts: {
  send: (payload: DaemonCommand) => void;
  isOpen: () => boolean;
  getHostId: () => string;
  sessions: () => SessionSummary[];
  projects: () => Project[];
  toast: (message: string, kind?: "ok" | "err") => void;
  showConfirm: (o: { title?: string; message?: string; confirmText?: string; cancelText?: string; danger?: boolean }) => Promise<boolean>;
  isHostOnline: () => boolean;
  isSessionUnread?: (s: SessionSummary) => boolean;
}) {
  const [activeProjectId, setActiveProjectId] = createSignal<string>("");
  const [showNewProjectModal, setShowNewProjectModal] = createSignal(false);
  const [newProjectPath, setNewProjectPath] = createSignal("");
  const [projectMenuOpen, setProjectMenuOpen] = createSignal(false);
  const [newProjectMenuOpen, setNewProjectMenuOpen] = createSignal(false);
  const [sessionMenu, setSessionMenu] = createSignal<{
    sessionId: string;
    anchor: HTMLElement;
    fallback: SessionSummary;
  } | null>(null);
  const [projectMenu, setProjectMenu] = createSignal<{
    projectId: string;
    anchor: HTMLElement;
    fallback: Project;
  } | null>(null);

  const activeProject = createMemo(() => {
    const list = opts.projects();
    if (list.length === 0) return null;
    return list.find((p) => p.id === activeProjectId()) ?? list[0] ?? null;
  });

  // Default project: the one holding the newest conversation (computed from
  // the mirrored data — same answer on every device), else the first one.
  // "Newest" follows sidebar order: the session sorting first wins.
  const newestSessionProjectId = createMemo(() => {
    let best: SessionSummary | null = null;
    for (const s of opts.sessions()) {
      // Talk and personal app sessions live outside regular project lists.
      if (isTalkSession(s) || isAppSession(s)) continue;
      if (!best || compareSessions(s, best) < 0) best = s;
    }
    if (!best) return "";
    return projectForDirectory(best.cwd, opts.projects())?.id || "";
  });

  function pickProject(id: string) {
    setActiveProjectId(id);
  }

  // Host folder browser (NewProject modal) + creation.
  const [folderEntries, setFolderEntries] = createSignal<{ name: string; path: string }[]>([]);
  const [folderParent, setFolderParent] = createSignal("");
  const [folderCurrent, setFolderCurrent] = createSignal("");
  const [folderLoading, setFolderLoading] = createSignal(false);
  const [folderError, setFolderError] = createSignal("");
  const [creatingProject, setCreatingProject] = createSignal(false);
  const [folderNavStack, setFolderNavStack] = createSignal<string[]>([]);
  let pendingFolderPrev: string | null = null;
  let folderRequestId = "";
  let requestedPath = "";
  let projectCreationId = "";
  let projectCreateTimer: ReturnType<typeof setTimeout> | undefined;
  const [pendingProjectId, setPendingProjectId] = createSignal("");

  createEffect(() => {
    if (!showNewProjectModal()) {
      setFolderNavStack([]);
      pendingFolderPrev = null;
      clearTimeout(projectCreateTimer);
      projectCreateTimer = undefined;
      setCreatingProject(false);
    }
  });

  function revertPendingFolderNav() {
    if (pendingFolderPrev !== null) {
      const expected = pendingFolderPrev;
      pendingFolderPrev = null;
      setFolderNavStack((stack) =>
        stack.length > 0 && stack[stack.length - 1] === expected
          ? stack.slice(0, -1)
          : stack,
      );
    }
  }

  function requestFolders(path: string): boolean {
    requestedPath = path;
    setNewProjectPath(path);
    if (!opts.isOpen() || !opts.isHostOnline()) {
      setFolderError("Connect this host to browse its folders.");
      return false;
    }
    setFolderLoading(true);
    setFolderError("");
    folderRequestId = crypto.randomUUID();
    opts.send({ type: "browse_folders", path: path || "~", requestId: folderRequestId });
    return true;
  }
  function navigateFolder(path: string) {
    const target = path.trim() || "~";
    const prev = folderCurrent();
    if (prev && sameRemotePath(prev, target)) {
      requestFolders(target);
      return;
    }
    const ok = requestFolders(target);
    if (ok && prev && pendingFolderPrev === null) {
      pendingFolderPrev = prev;
      setFolderNavStack((stack) => [...stack, prev]);
    }
  }
  function stepBackFolder(): boolean {
    const stack = folderNavStack();
    if (stack.length === 0) return false;
    const prev = stack[stack.length - 1]!;
    pendingFolderPrev = null;
    setFolderNavStack(stack.slice(0, -1));
    requestFolders(prev);
    return true;
  }
  function goParentFolder() {
    const parent = folderParent();
    if (!parent) return;
    const stack = folderNavStack();
    if (stack.length > 0 && sameRemotePath(stack[stack.length - 1]!, parent)) {
      stepBackFolder();
      return;
    }
    pendingFolderPrev = null;
    requestFolders(parent);
  }
  function openNewProjectModal() {
    setFolderNavStack([]);
    pendingFolderPrev = null;
    setShowNewProjectModal(true);
    requestFolders(activeProject()?.path || "~");
  }
  function createProject() {
    if (creatingProject()) return;
    const reportError = (msg: string) => {
      if (showNewProjectModal()) setFolderError(msg);
      else opts.toast(msg, "err");
    };
    const rawPath = newProjectPath().trim();
    if (!rawPath) {
      reportError("Project folder cannot be empty");
      return;
    }
    if (!opts.getHostId()) {
      reportError("Connect a host first");
      return;
    }
    if (!opts.isOpen()) {
      // Frontend holds no state of its own — no offline project shadow copies.
      reportError("Not connected to host yet. Wait for online status");
      return;
    }
    setFolderError("");
    setCreatingProject(true);
    clearTimeout(projectCreateTimer);
    projectCreateTimer = setTimeout(() => {
      setCreatingProject(false);
    }, 15000);
    // Daemon is the source of truth; ack arrives as project_created.
    projectCreationId = crypto.randomUUID();
    opts.send({ type: "create_project", path: rawPath, requestId: projectCreationId });
  }
  async function deleteProject(id: string, e: MouseEvent) {
    e.stopPropagation();
    const ok = await opts.showConfirm({
      title: "Delete project?",
      message: "The project AND all of its conversations (transcripts and attached files) are permanently deleted from the host.\n\nThis action cannot be undone.",
      confirmText: "Delete",
      danger: true,
    });
    if (!ok) return;
    // The daemon cascades (wipes every conversation inside, then pings) —
    // the collections converge on their own; nothing local to purge by hand.
    if (opts.isOpen()) opts.send({ type: "delete_project", projectId: id });
  }
  function quickStartProject() {
    // Quick Start: project rooted at the host home dir + immediate conversation.
    if (!opts.getHostId()) {
      opts.toast("Connect a host first", "err");
      return;
    }
    if (!opts.isOpen()) {
      opts.toast("Not connected to host yet. Wait for online status", "err");
      return;
    }
    projectCreationId = crypto.randomUUID();
    opts.send({ type: "create_project", path: "~", requestId: projectCreationId });
  }
  /** folders event (with requestId guard). */
  function noteFolders(msg: FoldersEvent) {
    if (msg.requestId !== folderRequestId) return;
    setFolderLoading(false);
    if (msg.error) {
      revertPendingFolderNav();
      setFolderError(msg.error);
      return;
    }
    const resolvedPath = msg.path || "";
    if (pendingFolderPrev !== null) {
      pendingFolderPrev = null;
      setFolderNavStack((stack) =>
        stack.length > 0 && sameRemotePath(stack[stack.length - 1]!, resolvedPath)
          ? stack.slice(0, -1)
          : stack,
      );
    }
    setFolderEntries(msg.folders || []);
    setFolderParent(msg.parent || "");
    setFolderCurrent(resolvedPath);
    const cur = newProjectPath().trim();
    if (!cur || cur === requestedPath.trim()) {
      setNewProjectPath(resolvedPath);
    }
  }
  /** requestId guard for the folder browser (page dispatcher). */
  function isFolderRequest(requestId: string | undefined) {
    return requestId === folderRequestId;
  }
  /** requestId guard for create_project (page dispatcher). */
  function isProjectCreation(requestId: string | undefined) {
    return requestId === projectCreationId;
  }
  /** project_created event; returns the project when it matches our ack. */
  function noteProjectCreated(msg: ProjectCreatedEvent): { id: string; name?: string } | null {
    if (msg.requestId !== projectCreationId) return null;
    clearTimeout(projectCreateTimer);
    projectCreateTimer = undefined;
    setCreatingProject(false);
    const p = msg.project;
    if (!p?.id) return null;
    setShowNewProjectModal(false);
    setPendingProjectId(p.id);
    return p;
  }
  // Nested sidebar state: expanded projects (optimistic overlay + mirrored via SignalDB).
  const [optimisticCollapsed, setOptimisticCollapsed] = createSignal<Record<string, { collapsed: boolean; time: number }>>({});

  function isProjectExpanded(p: { id: string; collapsed?: boolean }) {
    const opt = optimisticCollapsed()[p.id];
    if (opt !== undefined) {
      return !opt.collapsed;
    }
    return !p.collapsed;
  }

  function toggleProjectExpanded(id: string) {
    const p = opts.projects().find((x) => x.id === id);
    const currentlyExpanded = isProjectExpanded(p ?? { id, collapsed: false });
    const nextCollapsed = currentlyExpanded;
    setOptimisticCollapsed((prev) => ({
      ...prev,
      [id]: { collapsed: nextCollapsed, time: Date.now() },
    }));
    if (opts.isOpen()) {
      opts.send({ type: "set_project_collapsed", projectId: id, collapsed: nextCollapsed });
    }
  }

  // Re-confirm with SignalDB response: clear optimistic entry once SignalDB reflects it
  createEffect(() => {
    const projs = opts.projects();
    const opt = optimisticCollapsed();
    const keys = Object.keys(opt);
    if (keys.length === 0) return;

    const now = Date.now();
    let changed = false;
    const next = { ...opt };

    for (const key of keys) {
      const p = projs.find((x) => x.id === key);
      const isRemoteConfirmed = p && (p.collapsed ?? false) === opt[key].collapsed;
      const isExpired = now - opt[key].time > 5000;
      if (isRemoteConfirmed || isExpired) {
        delete next[key];
        changed = true;
      }
    }

    if (changed) {
      setOptimisticCollapsed(next);
    }
  });

  const [expandedSessionLists, setExpandedSessionLists] = createSignal<Record<string, boolean>>({});
  function sortedSessions(list: SessionSummary[]) {
    // Live sessions first (running turn start, tie-break: session
    // creation), then finished ones (last turn end, tie-break: creation).
    return [...list].sort(compareSessions);
  }
  function visibleSessions(key: string, list: SessionSummary[]) {
    if (expandedSessionLists()[key]) return list;
    return sortedSessions(list).slice(0, 10);
  }
  function isSessionListExpanded(key: string): boolean {
    return !!expandedSessionLists()[key];
  }
  function toggleSessionListExpanded(key: string) {
    setExpandedSessionLists((prev) => ({ ...prev, [key]: !prev[key] }));
  }
  function hasHiddenUnreadSessions(key: string): boolean {
    if (expandedSessionLists()[key] || !opts.isSessionUnread) return false;
    const source =
      key === "talk"
        ? talkSessions()
        : key === "loose"
          ? looseSessions()
          : projectSessions(key);
    return sortedSessions(source).slice(10).some((item) => opts.isSessionUnread!(item));
  }
  function sessionsOfProject(projectId: string) {
    return opts.sessions().filter((s) => projectForDirectory(s.cwd, opts.projects())?.id === projectId);
  }
  function isAppSession(s: SessionSummary) {
    return Boolean(s.appId) || s.kind === "app_builder";
  }
  // Talk conversations live in their own sidebar view (they sit in the
  // Home project on disk, but are not project work): the Projects lists
  // exclude them, the Talk view lists exactly them, flat by recency.
  function isTalkSession(s: SessionSummary) {
    return !isAppSession(s) && (s.options?.mode || "").toLowerCase() === "talk";
  }
  function projectSessions(projectId: string) {
    return sortedSessions(
      sessionsOfProject(projectId).filter((s) => !isTalkSession(s) && !isAppSession(s)),
    );
  }
  function looseSessions() {
    return sortedSessions(
      opts
        .sessions()
        .filter((s) => !isTalkSession(s) && !isAppSession(s) && !projectForDirectory(s.cwd, opts.projects())),
    );
  }
  function talkSessions() {
    return sortedSessions(opts.sessions().filter(isTalkSession));
  }

  // Sidebar list view: project tree vs. flat talk list. Persisted so a
  // reload lands back on the view the user left open.
  const [sidebarView, setSidebarViewSignal] = createSignal<"projects" | "talk">(
    (() => {
      try { return localStorage.getItem("llmgw-rc-sidebar-view") === "talk" ? "talk" : "projects"; } catch { return "projects"; }
    })(),
  );
  function setSidebarView(v: "projects" | "talk") {
    if (v !== sidebarView() && selectionMode()) {
      setSelectedSessions(new Set<string>());
    }
    setSidebarViewSignal(v);
    try { localStorage.setItem("llmgw-rc-sidebar-view", v); } catch {}
  }

  // Filter + daemon search (history).
  const [sessionFilter, setSessionFilter] = createSignal<string>("");
  function matchQuery(s: SessionSummary) {
    const q = sessionFilter().toLowerCase().trim();
    if (!q) return true;
    return (
      s.title.toLowerCase().includes(q) ||
      s.cwd.toLowerCase().includes(q) ||
      s.model.toLowerCase().includes(q)
    );
  }
  function matchedByCwd(s: SessionSummary) {
    const q = sessionFilter().toLowerCase().trim();
    if (!q) return false;
    return !s.title.toLowerCase().includes(q) && s.cwd.toLowerCase().includes(q);
  }
  const [searchResults, setSearchResults] = createSignal<import("../viewTypes").SearchHit[]>([]);
  const [searchLoading, setSearchLoading] = createSignal(false);
  let searchTimer: ReturnType<typeof setTimeout> | null = null;
  let searchLoadingTimer: ReturnType<typeof setTimeout> | null = null;
  let searchSeq = 0;
  let latestSearchReqId = "";
  // Debounced daemon full-text search (transcripts live on the host).
  function queueDaemonSearch(q: string) {
    if (searchTimer != null) clearTimeout(searchTimer);
    searchTimer = null;
    if (searchLoadingTimer != null) clearTimeout(searchLoadingTimer);
    searchLoadingTimer = null;
    const query = q.trim();
    if (query.length < 2) {
      latestSearchReqId = "";
      setSearchLoading(false);
      setSearchResults([]);
      return;
    }
    const requestId = `search_${++searchSeq}`;
    latestSearchReqId = requestId;
    if (opts.isOpen()) setSearchLoading(true);
    searchTimer = setTimeout(() => {
      searchTimer = null;
      if (latestSearchReqId !== requestId) return;
      if (opts.isOpen()) {
        opts.send({ type: "search", query, limit: 30, requestId });
        searchLoadingTimer = setTimeout(() => {
          searchLoadingTimer = null;
          if (latestSearchReqId === requestId) setSearchLoading(false);
        }, 5000);
      } else {
        setSearchLoading(false);
      }
    }, 300);
  }
  onCleanup(() => {
    if (searchTimer != null) {
      clearTimeout(searchTimer);
      searchTimer = null;
    }
    if (searchLoadingTimer != null) {
      clearTimeout(searchLoadingTimer);
      searchLoadingTimer = null;
    }
    clearTimeout(projectCreateTimer);
    projectCreateTimer = undefined;
    latestSearchReqId = "";
    setSearchLoading(false);
    setCreatingProject(false);
  });
  function noteSearchResults(msg: SearchResultsEvent) {
    if (msg.requestId) {
      if (!latestSearchReqId || msg.requestId !== latestSearchReqId) return;
    } else if (typeof msg.query === "string" && msg.query.trim() !== sessionFilter().trim()) {
      return;
    }
    if (searchLoadingTimer != null) {
      clearTimeout(searchLoadingTimer);
      searchLoadingTimer = null;
    }
    setSearchLoading(false);
    const raw = Array.isArray(msg.results) ? msg.results : [];
    setSearchResults(
      raw.map((r: any) => ({
        sessionId: r.sessionId || "",
        title: r.title || "",
        cwd: r.cwd || "",
        updatedAt: r.updatedAt ?? 0,
        snippet: r.snippet || "",
        matchCount: r.matchCount ?? 0,
        messageIdx: typeof r.messageIdx === "number" ? r.messageIdx : (typeof r.index === "number" ? r.index : undefined),
        field: typeof r.field === "string" && r.field ? r.field : undefined,
      })),
    );
  }

  // Rename inline.
  const [renamingId, setRenamingId] = createSignal<string | null>(null);
  const [renameText, setRenameText] = createSignal("");
  function submitRename(id: string) {
    const t = renameText().trim();
    if (!t) {
      setRenamingId(null);
      return;
    }
    opts.send({ type: "rename_session", sessionId: id, title: t });
    setRenamingId(null);
  }

  // Selection mode for bulk ops (chatbot thread selection).
  const [selectionMode, setSelectionMode] = createSignal(false);
  const [selectedSessions, setSelectedSessions] = createSignal<Set<string>>(new Set());
  function toggleSessionSelect(id: string) {
    setSelectedSessions((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  }
  function scopedSessions() {
    return sidebarView() === "talk"
      ? talkSessions()
      : opts.sessions().filter((s) => !isTalkSession(s) && !isAppSession(s));
  }
  function selectAllSessions() {
    const scoped = scopedSessions();
    if (scoped.length === 0) return;
    const allSelected = scoped.every((s) => selectedSessions().has(s.id));
    if (allSelected) {
      setSelectedSessions((prev) => {
        const next = new Set(prev);
        for (const s of scoped) next.delete(s.id);
        return next;
      });
    } else {
      setSelectedSessions(new Set<string>(scoped.map((s) => s.id)));
    }
  }
  function exitSelectionMode() {
    setSelectionMode(false);
    setSelectedSessions(new Set<string>());
  }
  function togglePin(id: string, e: MouseEvent) {
    e.stopPropagation();
    // Command only — the daemon's change ping brings the new pin state.
    if (opts.isOpen()) opts.send({ type: "toggle_pin", sessionId: id });
  }
  async function pinSelected() {
    const ids = [...selectedSessions()];
    if (ids.length === 0) return;
    const allPinned = ids.every((id) => opts.sessions().find((s) => s.id === id)?.pinned);
    const target = !allPinned;
    for (const id of ids) {
      const cur = opts.sessions().find((s) => s.id === id);
      if (!cur || !!cur.pinned === target) continue;
      if (opts.isOpen()) opts.send({ type: "toggle_pin", sessionId: id });
    }
    exitSelectionMode();
  }
  async function deleteSelected() {
    const ids = [...selectedSessions()];
    if (ids.length === 0) return;
    const ok = await opts.showConfirm({
      title: `Delete ${ids.length} conversation${ids.length === 1 ? "" : "s"}?`,
      message: `This will permanently delete ${ids.length} conversation${ids.length === 1 ? "" : "s"} from the host.\n\nThis action cannot be undone.`,
      confirmText: "Delete",
      danger: true,
    });
    if (!ok) return;
    for (const id of ids) opts.send({ type: "delete_session", sessionId: id });
    exitSelectionMode();
  }
  function dropVanishedSession(id: string) {
    if (selectedSessions().has(id)) {
      setSelectedSessions((prev) => {
        const next = new Set(prev);
        next.delete(id);
        return next;
      });
    }
  }

  return {
    activeProjectId, setActiveProjectId, activeProject, newestSessionProjectId,
    showNewProjectModal, setShowNewProjectModal, newProjectPath, setNewProjectPath,
    projectMenuOpen, setProjectMenuOpen, newProjectMenuOpen, setNewProjectMenuOpen,
    sessionMenu, setSessionMenu, projectMenu, setProjectMenu,
    pickProject, openNewProjectModal,
    folderEntries, folderParent, folderCurrent, folderLoading, folderError, folderNavStack,
    creatingProject, setCreatingProject,
    setFolderLoading, setFolderError, noteFolderRequestFailed: revertPendingFolderNav,
    requestFolders, navigateFolder, stepBackFolder, goParentFolder,
    createProject, deleteProject, quickStartProject,
    pendingProjectId, setPendingProjectId,
    noteFolders, noteProjectCreated,
    isFolderRequest, isProjectCreation,
    isProjectExpanded, toggleProjectExpanded,
    sortedSessions, visibleSessions,
    isSessionListExpanded, toggleSessionListExpanded, hasHiddenUnreadSessions,
    sessionsOfProject, projectSessions, looseSessions, talkSessions, isTalkSession,
    sidebarView, setSidebarView,
    sessionFilter, setSessionFilter, matchQuery, matchedByCwd,
    searchResults, setSearchResults, searchLoading, queueDaemonSearch, noteSearchResults,
    renamingId, setRenamingId, renameText, setRenameText, submitRename,
    selectionMode, setSelectionMode, selectedSessions, setSelectedSessions,
    toggleSessionSelect, selectAllSessions, exitSelectionMode, togglePin, pinSelected, deleteSelected,
    dropVanishedSession,
  };
}

export type Projects = ReturnType<typeof createProjects>;
