import React, { useState, useEffect, useMemo, useRef, useCallback } from "react";
import {
  rpc,
  useAppQuery,
  useAppMutation,
  useAppEvent,
  useAppToast,
  AppToaster,
  Modal,
  ConfirmButton,
} from "indirect/app";
import "./styles.css";

interface QuickAccessItem {
  label: string;
  path: string;
  iconKind: string;
}

interface DriveItem {
  label: string;
  shortLabel?: string;
  path: string;
}

interface PlaceEntry {
  id: string;
  path: string;
  label: string;
}

interface OverviewResponse {
  homeDir?: string;
  separator?: string;
  isWindows?: boolean;
  quickAccess?: QuickAccessItem[];
  drives?: DriveItem[];
  favorites?: PlaceEntry[];
  recent?: PlaceEntry[];
}

interface FileEntry {
  name: string;
  path: string;
  isDir: boolean;
  size: number;
  modifiedAt: number;
  ext: string;
  kind: string;
  relativePath?: string;
  parentPath?: string;
}

interface Breadcrumb {
  label: string;
  path: string;
}

interface DirStats {
  total: number;
  folders: number;
  files: number;
  totalBytes: number;
  hiddenCount?: number;
}

interface ListDirResponse {
  path?: string;
  name?: string;
  parentPath?: string;
  breadcrumbs?: Breadcrumb[];
  entries?: FileEntry[];
  stats?: DirStats;
  isPinned?: boolean;
  truncated?: boolean;
}

interface SearchTreeResponse {
  root?: string;
  query?: string;
  matches?: FileEntry[];
  scanned?: number;
  truncated?: boolean;
}

interface PreviewResponse {
  kind: "image" | "text" | "binary" | "directory";
  name: string;
  path: string;
  size: number;
  modifiedAt: number;
  ext: string;
  fileKind: string;
  editable?: boolean;
  dataUrl?: string;
  mime?: string;
  content?: string;
  lineCount?: number;
  message?: string;
}

interface AiSummaryState {
  path: string;
  summary: string;
  itemCount: number;
  analyzedCount: number;
}

interface ClipboardState {
  mode: "copy" | "cut";
  paths: string[];
}

type SortField = "name" | "modifiedAt" | "kind" | "size";
type SortDir = "asc" | "desc";
type ViewMode = "details" | "grid";

function formatBytes(n: unknown): string {
  const num = typeof n === "number" ? n : Number(n);
  if (!Number.isFinite(num) || num < 0) return "—";
  if (num < 1024) return `${num} B`;
  if (num < 1024 * 1024) return `${(num / 1024).toFixed(1)} KB`;
  if (num < 1024 * 1024 * 1024) return `${(num / (1024 * 1024)).toFixed(1)} MB`;
  return `${(num / (1024 * 1024 * 1024)).toFixed(2)} GB`;
}

function formatDate(ms: unknown): string {
  const num = typeof ms === "number" ? ms : Number(ms);
  if (!Number.isFinite(num) || num <= 0) return "—";
  try {
    const d = new Date(num);
    if (Number.isNaN(d.getTime())) return "—";
    const now = new Date();
    const sameYear = d.getFullYear() === now.getFullYear();
    const datePart = d.toLocaleDateString(undefined, sameYear
      ? { month: "short", day: "numeric" }
      : { year: "numeric", month: "short", day: "numeric" });
    const timePart = d.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" });
    return `${datePart}, ${timePart}`;
  } catch {
    return "—";
  }
}

function samePathLoose(a: string, b: string, isWindows = false): boolean {
  if (!a || !b) return false;
  if (isWindows) {
    const na = a.replace(/\//g, "\\").replace(/\\+$/, "").toLowerCase();
    const nb = b.replace(/\//g, "\\").replace(/\\+$/, "").toLowerCase();
    if (na === "" && nb === "") return a.toLowerCase() === b.toLowerCase();
    return na === nb;
  }
  const na = a.replace(/\/+$/, "");
  const nb = b.replace(/\/+$/, "");
  if (na === "" && nb === "") return a === b;
  return na === nb;
}

function copyTextSafe(text: string): boolean {
  try {
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.setAttribute("readonly", "true");
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    ta.style.left = "-9999px";
    document.body.appendChild(ta);
    ta.select();
    const ok = typeof document.execCommand === "function" ? document.execCommand("copy") : false;
    document.body.removeChild(ta);
    return ok;
  } catch {
    return false;
  }
}

function Icon({ name, size = 15 }: { name: string; size?: number }) {
  const common = {
    width: size,
    height: size,
    viewBox: "0 0 16 16",
    fill: "none",
    stroke: "currentColor",
    strokeWidth: 1.45,
    strokeLinecap: "round" as const,
    strokeLinejoin: "round" as const,
    "aria-hidden": true,
  };

  switch (name) {
    case "back":
      return <svg {...common}><path d="M10 3.5L5.5 8 10 12.5" /><path d="M6 8h7" /></svg>;
    case "forward":
      return <svg {...common}><path d="M6 3.5L10.5 8 6 12.5" /><path d="M10 8H3" /></svg>;
    case "up":
      return <svg {...common}><path d="M3.5 7.5L8 3l4.5 4.5" /><path d="M8 3.5V13" /></svg>;
    case "refresh":
      return <svg {...common}><path d="M13 8a5 5 0 1 1-1.35-3.4" /><path d="M13 3v2.5h-2.5" /></svg>;
    case "search":
      return <svg {...common}><circle cx="7" cy="7" r="4.5" /><path d="M10.5 10.5L14 14" /></svg>;
    case "close":
      return <svg {...common}><path d="M4 4l8 8M12 4l-8 8" /></svg>;
    case "sidebar":
      return <svg {...common}><rect x="2" y="2.5" width="12" height="11" rx="1.8" /><path d="M6 2.5v11" /></svg>;
    case "chevronRight":
      return <svg {...common}><path d="M6 3.5L10.5 8 6 12.5" /></svg>;
    case "home":
      return <svg {...common}><path d="M2.5 7.2L8 2.5l5.5 4.7" /><path d="M4 6.5V13h3V9.5h2V13h3V6.5" /></svg>;
    case "desktop":
      return <svg {...common}><rect x="2" y="2.5" width="12" height="8.5" rx="1.5" /><path d="M5.5 13.5h5M8 11v2.5" /></svg>;
    case "documents":
      return <svg {...common}><path d="M4 2h5.5L12.5 5v9H4V2z" /><path d="M9.5 2v3h3M6 8h4M6 10.5h3" /></svg>;
    case "downloads":
      return <svg {...common}><path d="M8 2.5v7.5" /><path d="M5 7.5L8 10.5l3-3" /><path d="M3 13h10" /></svg>;
    case "pictures":
      return <svg {...common}><rect x="2" y="3" width="12" height="10" rx="1.5" /><circle cx="5.5" cy="6.2" r="1" /><path d="M2.5 11.5l3.2-3 2.3 2 2.2-2.2 3.3 3.2" /></svg>;
    case "music":
      return <svg {...common}><path d="M6.5 11.5V4l6-1.2v7.5" /><circle cx="4.8" cy="11.8" r="1.7" /><circle cx="10.8" cy="10.6" r="1.7" /></svg>;
    case "videos":
      return <svg {...common}><rect x="2" y="3" width="12" height="10" rx="1.5" /><path d="M6.6 6l3.8 2-3.8 2V6z" fill="currentColor" stroke="none" /></svg>;
    case "drive":
      return <svg {...common}><rect x="2" y="4.5" width="12" height="7" rx="1.6" /><path d="M2 8.5h12" /><circle cx="11.5" cy="10" r="0.7" fill="currentColor" stroke="none" /></svg>;
    case "pin":
      return <svg {...common}><path d="M5.5 2.5h5l-.8 4.2 1.8 1.8H4.5l1.8-1.8-.8-4.2z" /><path d="M8 8.5V14" /></svg>;
    case "pinFilled":
      return <svg {...common}><path d="M5.5 2.5h5l-.8 4.2 1.8 1.8H4.5l1.8-1.8-.8-4.2z" fill="currentColor" /><path d="M8 8.5V14" /></svg>;
    case "clock":
      return <svg {...common}><circle cx="8" cy="8" r="5.5" /><path d="M8 4.8V8l2.2 1.5" /></svg>;
    case "folderPlus":
      return <svg {...common}><path d="M2 4.5A1.5 1.5 0 0 1 3.5 3h3l1.3 1.5h4.7A1.5 1.5 0 0 1 14 6v6a1.5 1.5 0 0 1-1.5 1.5h-9A1.5 1.5 0 0 1 2 12V4.5z" /><path d="M8 7v4M6 9h4" /></svg>;
    case "filePlus":
      return <svg {...common}><path d="M4 2h5l3.5 3.5V14H4V2z" /><path d="M9 2v3.5h3.5M8 7.5v4M6 9.5h4" /></svg>;
    case "cut":
      return <svg {...common}><circle cx="4.5" cy="11.5" r="1.8" /><circle cx="11.5" cy="11.5" r="1.8" /><path d="M5.7 10L11 3M10.3 10L5 3" /></svg>;
    case "copy":
      return <svg {...common}><rect x="5.5" y="5" width="8" height="9" rx="1.4" /><path d="M10.5 5V3.4A1.4 1.4 0 0 0 9.1 2H3.9A1.4 1.4 0 0 0 2.5 3.4v6.2A1.4 1.4 0 0 0 3.9 11h1.6" /></svg>;
    case "paste":
      return <svg {...common}><rect x="3" y="3.5" width="10" height="10.5" rx="1.5" /><path d="M5.8 3.5V2.3h4.4v1.2" /><path d="M5.8 8h4.4M5.8 10.5h3" /></svg>;
    case "rename":
      return <svg {...common}><path d="M2.5 13.5l2.5-.6 7.4-7.4a1.4 1.4 0 0 0-2-2L3 10.9l-.5 2.6z" /><path d="M9.2 4.7l2.1 2.1" /></svg>;
    case "trash":
      return <svg {...common}><path d="M3 4.5h10M6 4.5V3h4v1.5M4.5 4.5l.6 8.5h5.8l.6-8.5" /><path d="M6.8 7v4M9.2 7v4" /></svg>;
    case "list":
      return <svg {...common}><path d="M5.5 4h8M5.5 8h8M5.5 12h8" /><circle cx="3" cy="4" r="0.8" fill="currentColor" stroke="none" /><circle cx="3" cy="8" r="0.8" fill="currentColor" stroke="none" /><circle cx="3" cy="12" r="0.8" fill="currentColor" stroke="none" /></svg>;
    case "grid":
      return <svg {...common}><rect x="2.5" y="2.5" width="4.5" height="4.5" rx="1" /><rect x="9" y="2.5" width="4.5" height="4.5" rx="1" /><rect x="2.5" y="9" width="4.5" height="4.5" rx="1" /><rect x="9" y="9" width="4.5" height="4.5" rx="1" /></svg>;
    case "eye":
      return <svg {...common}><path d="M1.8 8s2.3-4 6.2-4 6.2 4 6.2 4-2.3 4-6.2 4-6.2-4-6.2-4z" /><circle cx="8" cy="8" r="1.8" /></svg>;
    case "eyeOff":
      return <svg {...common}><path d="M2 2l12 12M6.5 4.3A6.5 6.5 0 0 1 8 4c3.9 0 6.2 4 6.2 4a11 11 0 0 1-1.9 2.3M9.5 11.7A6.5 6.5 0 0 1 8 12c-3.9 0-6.2-4-6.2-4a11 11 0 0 1 2.4-2.7" /></svg>;
    case "sparkles":
      return <svg {...common}><path d="M8 2l1.4 3.6L13 7l-3.6 1.4L8 12l-1.4-3.6L3 7l3.6-1.4L8 2z" /><path d="M12.5 11l.6 1.4 1.4.6-1.4.6-.6 1.4-.6-1.4-1.4-.6 1.4-.6.6-1.4z" /></svg>;
    case "save":
      return <svg {...common}><path d="M3 2.5h8.2L13.5 4.8V13.5H3V2.5z" /><path d="M5.5 2.5v3.5h4.5V2.5M5 13.5V9.5h6v4" /></svg>;
    case "check":
      return <svg {...common}><path d="M3.5 8.5l3 3 6-6.5" /></svg>;
    case "Folder":
      return (
        <svg width={size} height={size} viewBox="0 0 16 16" fill="none" aria-hidden="true">
          <path
            d="M1.8 4.4C1.8 3.5 2.5 2.8 3.4 2.8h3.1c.4 0 .8.2 1.1.5l.8 1c.2.2.5.4.8.4h3.4c.9 0 1.6.7 1.6 1.6v5.5c0 .9-.7 1.6-1.6 1.6H3.4c-.9 0-1.6-.7-1.6-1.6V4.4z"
            fill="currentColor"
            fillOpacity="0.22"
            stroke="currentColor"
            strokeWidth="1.25"
          />
        </svg>
      );
    case "Image":
      return <svg {...common}><rect x="2" y="2.8" width="12" height="10.4" rx="1.6" /><circle cx="5.5" cy="6" r="1.1" /><path d="M2.5 11.5l3.1-3.1 2.2 2.1 2.3-2.4 3.4 3.4" /></svg>;
    case "Code":
      return <svg {...common}><path d="M5.5 4.5L2 8l3.5 3.5M10.5 4.5L14 8l-3.5 3.5M9 3.5L7 12.5" /></svg>;
    case "JSON":
      return <svg {...common}><path d="M5.8 3c-1.1 0-1.6.6-1.6 1.7v1.7c0 .8-.5 1.3-1.2 1.6.7.3 1.2.8 1.2 1.6v1.7c0 1.1.5 1.7 1.6 1.7M10.2 3c1.1 0 1.6.6 1.6 1.7v1.7c0 .8.5 1.3 1.2 1.6-.7.3-1.2.8-1.2 1.6v1.7c0 1.1-.5 1.7-1.6 1.7" /></svg>;
    case "Markdown":
      return <svg {...common}><rect x="2" y="3" width="12" height="10" rx="1.5" /><path d="M4.5 10V6l1.8 2.2L8.1 6v4M11 6v4M9.8 8.7L11 10l1.2-1.3" /></svg>;
    case "Document":
      return <svg {...common}><path d="M3.8 2h5.4L12.5 5.3V14H3.8V2z" /><path d="M9.2 2v3.3h3.3M5.8 7.8h4.5M5.8 10.3h3.5" /></svg>;
    case "Spreadsheet":
      return <svg {...common}><rect x="2.2" y="2.5" width="11.6" height="11" rx="1.5" /><path d="M2.2 6h11.6M2.2 9.5h11.6M6.5 6v7.5" /></svg>;
    case "Archive":
      return <svg {...common}><rect x="2.5" y="2.5" width="11" height="11" rx="1.6" /><path d="M8 2.5v11M6.7 5h1.3M8 7h1.3M6.7 9h1.3" /></svg>;
    case "Audio":
      return <svg {...common}><path d="M6.5 11.4V3.8l6-1.2v7.6" /><circle cx="4.8" cy="11.7" r="1.7" /><circle cx="10.8" cy="10.5" r="1.7" /></svg>;
    case "Video":
      return <svg {...common}><rect x="2" y="3" width="12" height="10" rx="1.6" /><path d="M6.6 5.9l4 2.1-4 2.1V5.9z" fill="currentColor" stroke="none" /></svg>;
    case "Executable":
      return <svg {...common}><rect x="2" y="2.5" width="12" height="11" rx="1.6" /><path d="M4.8 6.2L7 8l-2.2 1.8M8.2 9.8h3" /></svg>;
    default:
      return <svg {...common}><path d="M3.8 2h5.4L12.5 5.3V14H3.8V2z" /><path d="M9.2 2v3.3h3.3" /></svg>;
  }
}

export default function App() {
  const toast = useAppToast();

  const [currentPath, setCurrentPath] = useState<string>("");
  const [navHistory, setNavHistory] = useState<{ stack: string[]; idx: number }>({
    stack: [],
    idx: -1,
  });

  const [viewMode, setViewMode] = useState<ViewMode>("details");
  const [sortBy, setSortBy] = useState<SortField>("name");
  const [sortDir, setSortDir] = useState<SortDir>("asc");
  const [showHidden, setShowHidden] = useState<boolean>(false);
  const [previewOpen, setPreviewOpen] = useState<boolean>(() =>
    typeof window !== "undefined" ? window.innerWidth > 1024 : true,
  );
  const [sidebarOpen, setSidebarOpen] = useState<boolean>(false);

  const [addressEditing, setAddressEditing] = useState<boolean>(false);
  const [addressDraft, setAddressDraft] = useState<string>("");
  const addressInputRef = useRef<HTMLInputElement | null>(null);

  const [searchText, setSearchText] = useState<string>("");
  const [deepSearchActive, setDeepSearchActive] = useState<boolean>(false);
  const [deepSearchData, setDeepSearchData] = useState<SearchTreeResponse | null>(null);
  const [deepSearchLoading, setDeepSearchLoading] = useState<boolean>(false);

  const [selectedPaths, setSelectedPaths] = useState<string[]>([]);
  const [anchorPath, setAnchorPath] = useState<string>("");
  const [clipboard, setClipboard] = useState<ClipboardState | null>(null);

  const [previewData, setPreviewData] = useState<PreviewResponse | null>(null);
  const [previewLoading, setPreviewLoading] = useState<boolean>(false);
  const [previewError, setPreviewError] = useState<string>("");
  const [imageDims, setImageDims] = useState<{ w: number; h: number } | null>(null);

  const [editingText, setEditingText] = useState<boolean>(false);
  const [editorDraft, setEditorDraft] = useState<string>("");
  const [editorDirty, setEditorDirty] = useState<boolean>(false);

  const [aiSummary, setAiSummary] = useState<AiSummaryState | null>(null);
  const [rightTab, setRightTab] = useState<"preview" | "ai">("preview");

  // Modals
  const [folderModalOpen, setFolderModalOpen] = useState<boolean>(false);
  const [folderNameDraft, setFolderNameDraft] = useState<string>("");

  const [fileModalOpen, setFileModalOpen] = useState<boolean>(false);
  const [fileNameDraft, setFileNameDraft] = useState<string>("");
  const [fileContentDraft, setFileContentDraft] = useState<string>("");

  const [renameModalOpen, setRenameModalOpen] = useState<boolean>(false);
  const [renameTarget, setRenameTarget] = useState<FileEntry | null>(null);
  const [renameDraft, setRenameDraft] = useState<string>("");

  const [deleteModalOpen, setDeleteModalOpen] = useState<boolean>(false);

  const overviewQuery = useAppQuery("getOverview", {});
  const dirQuery = useAppQuery("listDir", {
    path: currentPath,
    showHidden,
    sortBy,
    sortDir,
  });

  const overview = (overviewQuery.data || {}) as OverviewResponse;
  const dirData = (dirQuery.data || {}) as ListDirResponse;
  const isWindows = Boolean(overview.isWindows);

  const quickAccess = useMemo(
    () => (Array.isArray(overview.quickAccess) ? overview.quickAccess : []),
    [overview.quickAccess],
  );
  const drives = useMemo(
    () => (Array.isArray(overview.drives) ? overview.drives : []),
    [overview.drives],
  );
  const favorites = useMemo(
    () => (Array.isArray(overview.favorites) ? overview.favorites : []),
    [overview.favorites],
  );
  const recentPlaces = useMemo(
    () => (Array.isArray(overview.recent) ? overview.recent : []),
    [overview.recent],
  );

  const activePath = typeof dirData.path === "string" && dirData.path ? dirData.path : currentPath;
  const activeFolderName = typeof dirData.name === "string" && dirData.name ? dirData.name : "Files";
  const parentPath = typeof dirData.parentPath === "string" ? dirData.parentPath : "";
  const breadcrumbs = useMemo(
    () => (Array.isArray(dirData.breadcrumbs) ? dirData.breadcrumbs : []),
    [dirData.breadcrumbs],
  );
  const rawEntries = useMemo(
    () => (Array.isArray(dirData.entries) ? dirData.entries : []),
    [dirData.entries],
  );
  const isPinned = Boolean(dirData.isPinned);

  const activePathRef = useRef<string>("");
  activePathRef.current = activePath;
  const currentPathRef = useRef<string>("");
  currentPathRef.current = currentPath;
  const dirHasErrorRef = useRef<boolean>(false);
  dirHasErrorRef.current = Boolean(dirQuery.error);
  const previewPathRef = useRef<string>("");
  previewPathRef.current = previewData?.path || "";
  const aiSummaryRef = useRef<AiSummaryState | null>(null);
  aiSummaryRef.current = aiSummary;

  const refreshTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const pendingOverviewRef = useRef<boolean>(false);
  const dirRefetchRef = useRef(dirQuery.refetch);
  dirRefetchRef.current = dirQuery.refetch;
  const overviewRefetchRef = useRef(overviewQuery.refetch);
  overviewRefetchRef.current = overviewQuery.refetch;

  const scheduleRefresh = useCallback((includeOverview = false) => {
    if (includeOverview) pendingOverviewRef.current = true;
    if (refreshTimerRef.current) clearTimeout(refreshTimerRef.current);
    refreshTimerRef.current = setTimeout(() => {
      refreshTimerRef.current = null;
      const withOverview = pendingOverviewRef.current;
      pendingOverviewRef.current = false;
      dirRefetchRef.current();
      if (withOverview) overviewRefetchRef.current();
    }, 60);
  }, []);

  useEffect(() => {
    return () => {
      if (refreshTimerRef.current) clearTimeout(refreshTimerRef.current);
    };
  }, []);

  // Seed initial history once first directory resolves (without altering currentPath to avoid a duplicate listDir fetch).
  useEffect(() => {
    if (dirData.path) {
      setNavHistory((prev) =>
        prev.stack.length === 0 ? { stack: [dirData.path!], idx: 0 } : prev,
      );
    }
  }, [dirData.path]);

  // Refresh overview (recent list) after navigating to a new folder (skip duplicate initial load).
  const prevLoadedPathRef = useRef<string>("");
  useEffect(() => {
    if (dirData.path && dirData.path !== prevLoadedPathRef.current) {
      const hadPrev = prevLoadedPathRef.current !== "";
      prevLoadedPathRef.current = dirData.path;
      if (hadPrev) {
        overviewRefetchRef.current();
      }
    }
  }, [dirData.path]);

  // Listen to backend fs_changed events and coalesce with mutation callbacks.
  useAppEvent("fs_changed", (payload: { op?: string } | null) => {
    const op = payload?.op;
    const needsOverview = !op || op === "rename" || op === "delete" || op === "pin";
    scheduleRefresh(needsOverview);
  });

  const visibleEntries = useMemo(() => {
    if (deepSearchActive) {
      return deepSearchData && Array.isArray(deepSearchData.matches) ? deepSearchData.matches : [];
    }
    const q = searchText.trim().toLowerCase();
    if (!q) return rawEntries;
    return rawEntries.filter((e) => e && String(e.name || "").toLowerCase().includes(q));
  }, [deepSearchActive, deepSearchData, rawEntries, searchText]);

  const entryByPath = useMemo(() => {
    const map = new Map<string, FileEntry>();
    for (const e of visibleEntries) {
      if (e && e.path) map.set(e.path, e);
    }
    return map;
  }, [visibleEntries]);

  const selectedSet = useMemo(() => new Set(selectedPaths), [selectedPaths]);
  const cutSet = useMemo(
    () => new Set(clipboard && clipboard.mode === "cut" ? clipboard.paths : []),
    [clipboard],
  );

  const selectedItems = useMemo(
    () => selectedPaths.map((p) => entryByPath.get(p)).filter((x): x is FileEntry => Boolean(x)),
    [selectedPaths, entryByPath],
  );
  const primarySelected = selectedItems.length === 1 ? selectedItems[0] : null;

  // Mutations
  const createFolderMut = useAppMutation("createFolder", {
    onSuccess: (res: { name?: string }) => {
      toast.success(`Created folder "${res?.name || folderNameDraft}"`);
      setFolderModalOpen(false);
      setFolderNameDraft("");
      scheduleRefresh(false);
    },
    onError: (err: Error) => toast.error(err.message || "Could not create folder"),
  });

  const createFileMut = useAppMutation("createFile", {
    onSuccess: (res: { name?: string; path?: string }) => {
      toast.success(`Created file "${res?.name || fileNameDraft}"`);
      setFileModalOpen(false);
      setFileNameDraft("");
      setFileContentDraft("");
      scheduleRefresh(false);
      if (res && res.path) {
        setSelectedPaths([res.path]);
        setAnchorPath(res.path);
        setPreviewOpen(true);
        setRightTab("preview");
      }
    },
    onError: (err: Error) => toast.error(err.message || "Could not create file"),
  });

  const renameMut = useAppMutation("renameItem", {
    onSuccess: (res: { to?: string; name?: string }) => {
      toast.success(`Renamed to "${res?.name || renameDraft}"`);
      setRenameModalOpen(false);
      setRenameTarget(null);
      setRenameDraft("");
      if (res && res.to) {
        setSelectedPaths([res.to]);
        setAnchorPath(res.to);
      }
      scheduleRefresh(true);
    },
    onError: (err: Error) => toast.error(err.message || "Could not rename item"),
  });

  const copyMut = useAppMutation("copyItems", {
    onSuccess: (res: { count?: number }) => {
      const n = Number(res?.count || 0);
      toast.success(`Copied ${n} ${n === 1 ? "item" : "items"}`);
      scheduleRefresh(false);
    },
    onError: (err: Error) => toast.error(err.message || "Could not copy items"),
  });

  const moveMut = useAppMutation("moveItems", {
    onSuccess: (res: { count?: number }) => {
      const n = Number(res?.count || 0);
      toast.success(`Moved ${n} ${n === 1 ? "item" : "items"}`);
      setClipboard(null);
      scheduleRefresh(false);
    },
    onError: (err: Error) => toast.error(err.message || "Could not move items"),
  });

  const deleteMut = useAppMutation("deleteItems", {
    onSuccess: (res: { count?: number }) => {
      const n = Number(res?.count || 0);
      toast.success(`Deleted ${n} ${n === 1 ? "item" : "items"}`);
      setDeleteModalOpen(false);
      setSelectedPaths([]);
      setAnchorPath("");
      setPreviewData(null);
      setEditingText(false);
      setEditorDirty(false);
      scheduleRefresh(true);
    },
    onError: (err: Error) => toast.error(err.message || "Could not delete items"),
  });

  const saveFileMut = useAppMutation("saveFile", {
    onSuccess: (
      res: { size?: number; modifiedAt?: number },
      payload?: { path?: string; content?: string },
    ) => {
      toast.success("Saved changes");
      const savedPath = payload?.path;
      const savedContent = typeof payload?.content === "string" ? payload.content : "";
      if (!savedPath || previewPathRef.current === savedPath) {
        setEditorDirty(false);
        setEditingText(false);
      }
      setPreviewData((prev) =>
        prev && (!savedPath || prev.path === savedPath)
          ? {
              ...prev,
              content: savedContent,
              lineCount: savedContent.length === 0 ? 0 : savedContent.split(/\r?\n/).length,
              size: typeof res?.size === "number" ? res.size : prev.size,
              modifiedAt: typeof res?.modifiedAt === "number" ? res.modifiedAt : prev.modifiedAt,
            }
          : prev,
      );
      scheduleRefresh(false);
    },
    onError: (err: Error) => toast.error(err.message || "Could not save file"),
  });

  const pinMut = useAppMutation("togglePin", {
    onSuccess: (res: { pinned?: boolean }) => {
      toast.info(res?.pinned ? "Pinned folder to sidebar" : "Unpinned folder");
      scheduleRefresh(true);
    },
    onError: (err: Error) => toast.error(err.message || "Could not update pin"),
  });

  const aiMut = useAppMutation("aiAnalyzeFolder", {
    onSuccess: (res: AiSummaryState) => {
      if (res && res.path && activePathRef.current && res.path !== activePathRef.current) {
        return;
      }
      setAiSummary(res);
      setRightTab("ai");
      setPreviewOpen(true);
    },
    onError: (err: Error) => {
      toast.error(err.message || "AI folder summary failed");
      if (!aiSummaryRef.current || aiSummaryRef.current.path !== activePathRef.current) {
        setRightTab("preview");
      }
    },
  });

  // Deep search cancellation refs
  const deepSearchSeqRef = useRef<number>(0);
  const deepSearchAbortRef = useRef<AbortController | null>(null);

  const cancelDeepSearch = useCallback(() => {
    deepSearchSeqRef.current++;
    if (deepSearchAbortRef.current) {
      try {
        deepSearchAbortRef.current.abort();
      } catch {}
      deepSearchAbortRef.current = null;
    }
    setDeepSearchLoading(false);
  }, []);

  useEffect(() => {
    return () => {
      if (deepSearchAbortRef.current) {
        try {
          deepSearchAbortRef.current.abort();
        } catch {}
      }
    };
  }, []);

  // Navigation helpers
  const navigateTo = useCallback(
    (target: string, pushHistory = true) => {
      const next = String(target || "").trim();
      if (!next) return;
      cancelDeepSearch();
      setDeepSearchActive(false);
      setDeepSearchData(null);
      setSearchText("");
      setSelectedPaths([]);
      setAnchorPath("");
      setAddressEditing(false);
      setSidebarOpen(false);
      setEditingText(false);
      setEditorDirty(false);
      setPreviewData(null);
      setPreviewError("");
      setAiSummary(null);
      setRightTab("preview");

      if (pushHistory) {
        setNavHistory((prev) => {
          const base = prev.idx >= 0 ? prev.stack.slice(0, prev.idx + 1) : prev.stack;
          if (base.length > 0 && samePathLoose(base[base.length - 1], next, isWindows)) {
            return { stack: base, idx: base.length - 1 };
          }
          const updated = [...base, next];
          return { stack: updated, idx: updated.length - 1 };
        });
      }
      const alreadySameTarget = currentPathRef.current
        ? samePathLoose(next, currentPathRef.current, isWindows)
        : samePathLoose(next, activePathRef.current, isWindows);
      if (!alreadySameTarget || dirHasErrorRef.current) {
        setCurrentPath(next);
      }
    },
    [cancelDeepSearch, isWindows],
  );

  const canGoBack = navHistory.idx > 0;
  const canGoForward = navHistory.idx >= 0 && navHistory.idx < navHistory.stack.length - 1;

  const goBack = useCallback(() => {
    if (navHistory.idx <= 0) return;
    const nextIdx = navHistory.idx - 1;
    const target = navHistory.stack[nextIdx];
    if (!target) return;
    setNavHistory((prev) => ({ ...prev, idx: nextIdx }));
    navigateTo(target, false);
  }, [navHistory, navigateTo]);

  const goForward = useCallback(() => {
    if (navHistory.idx < 0 || navHistory.idx >= navHistory.stack.length - 1) return;
    const nextIdx = navHistory.idx + 1;
    const target = navHistory.stack[nextIdx];
    if (!target) return;
    setNavHistory((prev) => ({ ...prev, idx: nextIdx }));
    navigateTo(target, false);
  }, [navHistory, navigateTo]);

  const goUp = useCallback(() => {
    if (!parentPath) return;
    navigateTo(parentPath, true);
  }, [parentPath, navigateTo]);

  const refreshAll = useCallback(() => {
    dirQuery.refetch();
    overviewQuery.refetch();
  }, [dirQuery, overviewQuery]);

  // Load preview whenever primary selected file changes and preview pane is open.
  const primarySelectedPath = primarySelected ? primarySelected.path : "";
  const primarySelectedIsDir = primarySelected ? primarySelected.isDir : false;
  const previewSeqRef = useRef<number>(0);
  useEffect(() => {
    if (!previewOpen) return;
    if (!primarySelectedPath || primarySelectedIsDir) {
      setPreviewData(null);
      setPreviewError("");
      setPreviewLoading(false);
      setEditingText(false);
      setEditorDirty(false);
      setImageDims(null);
      return;
    }

    const seq = ++previewSeqRef.current;
    setPreviewLoading(true);
    setPreviewError("");
    setEditingText(false);
    setEditorDirty(false);
    setImageDims(null);

    rpc("readPreview", { path: primarySelectedPath }).then(
      (res: PreviewResponse) => {
        if (previewSeqRef.current !== seq) return;
        setPreviewData(res && typeof res === "object" ? res : null);
        setEditorDraft(typeof res?.content === "string" ? res.content : "");
        setPreviewLoading(false);
      },
      (err: Error) => {
        if (previewSeqRef.current !== seq) return;
        setPreviewData(null);
        setPreviewError(err?.message || "Could not load file preview");
        setPreviewLoading(false);
      },
    );
  }, [previewOpen, primarySelectedPath, primarySelectedIsDir]);

  // Deep recursive search
  const runDeepSearch = useCallback(() => {
    const q = searchText.trim();
    if (!q) {
      cancelDeepSearch();
      setDeepSearchActive(false);
      setDeepSearchData(null);
      return;
    }
    cancelDeepSearch();
    const seq = ++deepSearchSeqRef.current;
    const ac = new AbortController();
    deepSearchAbortRef.current = ac;

    setDeepSearchActive(true);
    setDeepSearchData(null);
    setDeepSearchLoading(true);
    setSelectedPaths([]);
    setAnchorPath("");
    rpc(
      "searchTree",
      {
        root: activePath,
        query: q,
        maxResults: 150,
        showHidden,
      },
      { signal: ac.signal },
    ).then(
      (res: SearchTreeResponse) => {
        if (deepSearchSeqRef.current !== seq) return;
        if (deepSearchAbortRef.current === ac) deepSearchAbortRef.current = null;
        setDeepSearchData(res || { matches: [], scanned: 0 });
        setDeepSearchLoading(false);
      },
      (err: Error & { aborted?: boolean }) => {
        if (deepSearchSeqRef.current !== seq || err?.aborted || err?.name === "AbortError") return;
        if (deepSearchAbortRef.current === ac) deepSearchAbortRef.current = null;
        setDeepSearchLoading(false);
        toast.error(err?.message || "Deep search failed");
      },
    );
  }, [searchText, activePath, showHidden, toast, cancelDeepSearch]);

  const exitDeepSearch = useCallback(() => {
    cancelDeepSearch();
    setDeepSearchActive(false);
    setDeepSearchData(null);
    setSearchText("");
  }, [cancelDeepSearch]);

  // Selection logic (click, Ctrl/Cmd+click, Shift+click)
  const handleSelectItem = useCallback(
    (entry: FileEntry, ev: React.MouseEvent) => {
      const multi = ev.ctrlKey || ev.metaKey;
      const range = ev.shiftKey;

      if (range && anchorPath) {
        const aIdx = visibleEntries.findIndex((e) => e.path === anchorPath);
        const bIdx = visibleEntries.findIndex((e) => e.path === entry.path);
        if (aIdx >= 0 && bIdx >= 0) {
          const lo = Math.min(aIdx, bIdx);
          const hi = Math.max(aIdx, bIdx);
          const slice = visibleEntries.slice(lo, hi + 1).map((e) => e.path);
          setSelectedPaths(slice);
          return;
        }
      }
      if (multi) {
        setSelectedPaths((prev) =>
          prev.includes(entry.path) ? prev.filter((p) => p !== entry.path) : [...prev, entry.path],
        );
        setAnchorPath(entry.path);
        return;
      }
      setSelectedPaths([entry.path]);
      setAnchorPath(entry.path);
      if (!entry.isDir) {
        setRightTab("preview");
      }
    },
    [anchorPath, visibleEntries],
  );

  const toggleItemCheckbox = useCallback((entry: FileEntry, ev: React.MouseEvent) => {
    ev.stopPropagation();
    setSelectedPaths((prev) =>
      prev.includes(entry.path) ? prev.filter((p) => p !== entry.path) : [...prev, entry.path],
    );
    setAnchorPath(entry.path);
  }, []);

  const toggleSelectAll = useCallback(() => {
    if (visibleEntries.length === 0) return;
    if (selectedPaths.length === visibleEntries.length) {
      setSelectedPaths([]);
      setAnchorPath("");
    } else {
      setSelectedPaths(visibleEntries.map((e) => e.path));
      setAnchorPath(visibleEntries[0].path);
    }
  }, [visibleEntries, selectedPaths.length]);

  const activateEntry = useCallback(
    (entry: FileEntry) => {
      if (entry.isDir) {
        navigateTo(entry.path, true);
      } else {
        setSelectedPaths([entry.path]);
        setAnchorPath(entry.path);
        setRightTab("preview");
        setPreviewOpen(true);
      }
    },
    [navigateTo],
  );

  const handleSortClick = useCallback(
    (field: SortField) => {
      if (sortBy === field) {
        setSortDir((d) => (d === "asc" ? "desc" : "asc"));
      } else {
        setSortBy(field);
        setSortDir(field === "modifiedAt" || field === "size" ? "desc" : "asc");
      }
    },
    [sortBy],
  );

  const handleCopySelection = useCallback(() => {
    if (selectedPaths.length === 0) return;
    setClipboard({ mode: "copy", paths: [...selectedPaths] });
    toast.info(`Copied ${selectedPaths.length} ${selectedPaths.length === 1 ? "item" : "items"} to clipboard`);
  }, [selectedPaths, toast]);

  const handleCutSelection = useCallback(() => {
    if (selectedPaths.length === 0) return;
    setClipboard({ mode: "cut", paths: [...selectedPaths] });
    toast.info(`Cut ${selectedPaths.length} ${selectedPaths.length === 1 ? "item" : "items"} to clipboard`);
  }, [selectedPaths, toast]);

  const handlePaste = useCallback(() => {
    if (!clipboard || clipboard.paths.length === 0 || !activePath) return;
    if (clipboard.mode === "copy") {
      copyMut.mutate({ paths: clipboard.paths, targetDir: activePath });
    } else {
      moveMut.mutate({ paths: clipboard.paths, targetDir: activePath });
    }
  }, [clipboard, activePath, copyMut, moveMut]);

  const openRenameDialog = useCallback(() => {
    if (!primarySelected) return;
    setRenameTarget(primarySelected);
    setRenameDraft(primarySelected.name);
    setRenameModalOpen(true);
  }, [primarySelected]);

  const startAddressEdit = useCallback(() => {
    setAddressDraft(activePath);
    setAddressEditing(true);
    setTimeout(() => {
      if (addressInputRef.current) {
        addressInputRef.current.focus();
        addressInputRef.current.select();
      }
    }, 10);
  }, [activePath]);

  const commitAddressEdit = useCallback(
    (e: React.FormEvent) => {
      e.preventDefault();
      const target = addressDraft.trim();
      setAddressEditing(false);
      if (target && !samePathLoose(target, activePath, isWindows)) {
        navigateTo(target, true);
      }
    },
    [addressDraft, activePath, isWindows, navigateTo],
  );

  const handleSaveEditor = useCallback(() => {
    if (saveFileMut.loading || !previewData || !previewData.path || !editingText) return;
    saveFileMut.mutate({ path: previewData.path, content: editorDraft });
  }, [previewData, editingText, editorDraft, saveFileMut]);

  const handleCopyPath = useCallback(
    (p: string) => {
      if (!p) return;
      const ok = copyTextSafe(p);
      if (ok) toast.success("Path copied");
      else toast.info(p);
    },
    [toast],
  );

  const handleRunAiSummary = useCallback(() => {
    if (!activePath) return;
    setRightTab("ai");
    setPreviewOpen(true);
    aiMut.mutate({ path: activePath });
  }, [activePath, aiMut]);

  // Global keyboard shortcuts
  useEffect(() => {
    const anyModalOpen = folderModalOpen || fileModalOpen || renameModalOpen || deleteModalOpen;
    const onKeyDown = (ev: KeyboardEvent) => {
      if (anyModalOpen) return;
      const mod = ev.ctrlKey || ev.metaKey;
      const target = ev.target as HTMLElement | null;
      const tag = target ? String(target.tagName || "").toUpperCase() : "";
      const isTextInput = tag === "INPUT" || tag === "TEXTAREA" || (target && target.isContentEditable);

      if (mod && ev.key.toLowerCase() === "l") {
        ev.preventDefault();
        startAddressEdit();
        return;
      }

      if (mod && ev.key.toLowerCase() === "s" && editingText) {
        ev.preventDefault();
        handleSaveEditor();
        return;
      }

      if (isTextInput) return;

      if (ev.altKey && ev.key === "ArrowLeft") {
        ev.preventDefault();
        goBack();
        return;
      }
      if (ev.altKey && ev.key === "ArrowRight") {
        ev.preventDefault();
        goForward();
        return;
      }
      if (ev.key === "Backspace") {
        ev.preventDefault();
        goUp();
        return;
      }
      if (ev.key === "Enter" && primarySelected) {
        if (target && typeof target.closest === "function" && target.closest("button, a")) {
          return;
        }
        ev.preventDefault();
        activateEntry(primarySelected);
        return;
      }
      if (ev.key === "F2" && primarySelected) {
        ev.preventDefault();
        openRenameDialog();
        return;
      }
      if (ev.key === "Delete" && selectedPaths.length > 0) {
        ev.preventDefault();
        setDeleteModalOpen(true);
        return;
      }
      if (mod && ev.key.toLowerCase() === "a") {
        ev.preventDefault();
        setSelectedPaths(visibleEntries.map((e) => e.path));
        return;
      }
      if (mod && ev.key.toLowerCase() === "c" && selectedPaths.length > 0) {
        const selectedText = typeof window !== "undefined" ? window.getSelection()?.toString() : "";
        if (selectedText && selectedText.length > 0) return;
        ev.preventDefault();
        handleCopySelection();
        return;
      }
      if (mod && ev.key.toLowerCase() === "x" && selectedPaths.length > 0) {
        ev.preventDefault();
        handleCutSelection();
        return;
      }
      if (mod && ev.key.toLowerCase() === "v" && clipboard && clipboard.paths.length > 0) {
        ev.preventDefault();
        handlePaste();
        return;
      }
      if (ev.key === "Escape") {
        if (selectedPaths.length > 0) {
          setSelectedPaths([]);
          setAnchorPath("");
        } else if (deepSearchActive) {
          exitDeepSearch();
        }
      }
    };

    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [
    folderModalOpen,
    fileModalOpen,
    renameModalOpen,
    deleteModalOpen,
    editingText,
    primarySelected,
    selectedPaths,
    visibleEntries,
    clipboard,
    deepSearchActive,
    startAddressEdit,
    handleSaveEditor,
    goBack,
    goForward,
    goUp,
    activateEntry,
    openRenameDialog,
    handleCopySelection,
    handleCutSelection,
    handlePaste,
    exitDeepSearch,
  ]);

  const selectedBytes = useMemo(
    () => selectedItems.reduce((sum, it) => sum + (it.isDir ? 0 : Number(it.size || 0)), 0),
    [selectedItems],
  );
  const totalBytes = Number(dirData.stats?.totalBytes || 0);
  const allSelected = visibleEntries.length > 0 && selectedPaths.length === visibleEntries.length;
  const isBusy = dirQuery.loading || deepSearchLoading || copyMut.loading || moveMut.loading || deleteMut.loading;

  const activeAiSummary = useMemo(
    () => (aiSummary && aiSummary.path === activePath ? aiSummary : null),
    [aiSummary, activePath],
  );

  const aiBullets = useMemo(() => {
    if (!activeAiSummary || !activeAiSummary.summary) return [];
    const lines = activeAiSummary.summary
      .split(/\r?\n/)
      .map((l) => l.trim())
      .filter(Boolean);
    const bullets = lines.filter((l) => /^[-*•]\s+/.test(l)).map((l) => l.replace(/^[-*•]\s+/, ""));
    return bullets.length >= 2 ? bullets : [];
  }, [activeAiSummary]);

  const sortArrow = (field: SortField) => {
    if (sortBy !== field) return "";
    return sortDir === "asc" ? "↑" : "↓";
  };

  return (
    <div className="fe-root">
      {/* Row 1: Top Navigation & Address Bar */}
      <header className="fe-topbar">
        <div className="fe-nav-cluster">
          <button
            type="button"
            className="fe-icon-btn fe-mobile-menu-btn"
            title="Toggle navigation sidebar"
            aria-label="Toggle navigation sidebar"
            onClick={() => setSidebarOpen((v) => !v)}
          >
            <Icon name="sidebar" size={16} />
          </button>
          <button
            type="button"
            className="fe-icon-btn"
            title="Back (Alt+Left)"
            aria-label="Back"
            disabled={!canGoBack}
            onClick={goBack}
          >
            <Icon name="back" size={15} />
          </button>
          <button
            type="button"
            className="fe-icon-btn"
            title="Forward (Alt+Right)"
            aria-label="Forward"
            disabled={!canGoForward}
            onClick={goForward}
          >
            <Icon name="forward" size={15} />
          </button>
          <button
            type="button"
            className="fe-icon-btn"
            title="Up one level (Backspace)"
            aria-label="Up one level"
            disabled={!parentPath}
            onClick={goUp}
          >
            <Icon name="up" size={15} />
          </button>
          <button
            type="button"
            className="fe-icon-btn"
            title="Refresh"
            aria-label="Refresh"
            onClick={refreshAll}
          >
            <Icon name="refresh" size={14} />
          </button>
        </div>

        {/* Interactive Breadcrumb / Path Bar */}
        <div
          className={"fe-address-wrap" + (addressEditing ? " is-editing" : "")}
          onClick={(e) => {
            if (!addressEditing && e.target === e.currentTarget) {
              startAddressEdit();
            }
          }}
        >
          <span className="fe-address-icon">
            <Icon name="Folder" size={15} />
          </span>
          {addressEditing ? (
            <form className="fe-address-form" onSubmit={commitAddressEdit}>
              <input
                ref={addressInputRef}
                type="text"
                className="fe-address-input"
                aria-label="Directory path"
                value={addressDraft}
                onChange={(e) => setAddressDraft(e.target.value)}
                onBlur={() => setAddressEditing(false)}
                onKeyDown={(e) => {
                  if (e.key === "Escape") {
                    e.stopPropagation();
                    setAddressEditing(false);
                  }
                }}
              />
            </form>
          ) : (
            <nav
              className="fe-breadcrumbs"
              aria-label="Path breadcrumbs"
              onClick={(e) => {
                if (e.target === e.currentTarget) startAddressEdit();
              }}
            >
              {breadcrumbs.length === 0 ? (
                <button type="button" className="fe-crumb is-current" onClick={startAddressEdit}>
                  {activePath || "Home"}
                </button>
              ) : (
                breadcrumbs.map((crumb, idx) => (
                  <React.Fragment key={crumb.path}>
                    {idx > 0 ? (
                      <span className="fe-crumb-sep" aria-hidden="true">
                        <Icon name="chevronRight" size={12} />
                      </span>
                    ) : null}
                    <button
                      type="button"
                      className={"fe-crumb" + (idx === breadcrumbs.length - 1 ? " is-current" : "")}
                      onClick={(e) => {
                        e.stopPropagation();
                        navigateTo(crumb.path, true);
                      }}
                    >
                      {crumb.label}
                    </button>
                  </React.Fragment>
                ))
              )}
            </nav>
          )}
          <button
            type="button"
            className="fe-icon-btn"
            style={{ width: 24, height: 24 }}
            title="Edit path (Ctrl+L)"
            aria-label="Edit path"
            onClick={(e) => {
              e.stopPropagation();
              startAddressEdit();
            }}
          >
            <Icon name="rename" size={12} />
          </button>
        </div>

        {/* Search & Deep Search */}
        <div className="fe-search-cluster">
          <div className="fe-search-box">
            <span style={{ color: "var(--fe-faint)", display: "inline-flex" }}>
              <Icon name="search" size={14} />
            </span>
            <input
              type="text"
              className="fe-search-input"
              aria-label="Search files"
              placeholder={`Search in ${activeFolderName}...`}
              value={searchText}
              onChange={(e) => {
                setSearchText(e.target.value);
                if (!e.target.value.trim() && deepSearchActive) {
                  cancelDeepSearch();
                  setDeepSearchActive(false);
                  setDeepSearchData(null);
                }
              }}
              onKeyDown={(e) => {
                if (e.key === "Enter" && searchText.trim()) {
                  e.preventDefault();
                  runDeepSearch();
                } else if (e.key === "Escape") {
                  exitDeepSearch();
                }
              }}
            />
            {searchText ? (
              <button
                type="button"
                className="fe-search-clear"
                aria-label="Clear search"
                onClick={exitDeepSearch}
              >
                <Icon name="close" size={12} />
              </button>
            ) : null}
          </div>
          <button
            type="button"
            className={"fe-cmd-btn" + (deepSearchActive ? " is-active" : "")}
            style={{ height: 32, padding: "0 9px" }}
            disabled={!searchText.trim() || deepSearchLoading}
            title="Search recursively inside subfolders"
            onClick={runDeepSearch}
          >
            <span>Deep search</span>
          </button>
        </div>
      </header>

      {/* Row 2: Command Ribbon */}
      <div className="fe-ribbon" role="toolbar" aria-label="File actions">
        <div className="fe-ribbon-group">
          <button
            type="button"
            className="fe-cmd-btn is-primary"
            disabled={!activePath}
            onClick={() => {
              setFolderNameDraft("");
              setFolderModalOpen(true);
            }}
          >
            <Icon name="folderPlus" size={15} />
            <span>New folder</span>
          </button>
          <button
            type="button"
            className="fe-cmd-btn"
            disabled={!activePath}
            onClick={() => {
              setFileNameDraft("");
              setFileContentDraft("");
              setFileModalOpen(true);
            }}
          >
            <Icon name="filePlus" size={15} />
            <span>New file</span>
          </button>
          <button
            type="button"
            className={"fe-cmd-btn" + (isPinned ? " is-active" : "")}
            disabled={!activePath || pinMut.loading}
            title={isPinned ? "Unpin current folder" : "Pin current folder to sidebar"}
            onClick={() => pinMut.mutate({ path: activePath, label: activeFolderName })}
          >
            <Icon name={isPinned ? "pinFilled" : "pin"} size={14} />
            <span className="fe-cmd-label-hide-sm">{isPinned ? "Pinned" : "Pin"}</span>
          </button>

          <span className="fe-ribbon-sep" aria-hidden="true" />

          <button
            type="button"
            className="fe-cmd-btn"
            disabled={selectedPaths.length === 0}
            title="Cut (Ctrl+X)"
            onClick={handleCutSelection}
          >
            <Icon name="cut" size={14} />
            <span className="fe-cmd-label-hide-sm">Cut</span>
          </button>
          <button
            type="button"
            className="fe-cmd-btn"
            disabled={selectedPaths.length === 0}
            title="Copy (Ctrl+C)"
            onClick={handleCopySelection}
          >
            <Icon name="copy" size={14} />
            <span className="fe-cmd-label-hide-sm">Copy</span>
          </button>
          <button
            type="button"
            className="fe-cmd-btn"
            disabled={!clipboard || clipboard.paths.length === 0 || !activePath}
            title="Paste into current folder (Ctrl+V)"
            onClick={handlePaste}
          >
            <Icon name="paste" size={14} />
            <span className="fe-cmd-label-hide-sm">Paste</span>
            {clipboard && clipboard.paths.length > 0 ? (
              <span className="fe-pill-badge">
                {clipboard.paths.length} {clipboard.mode === "cut" ? "cut" : "copied"}
              </span>
            ) : null}
          </button>
          <button
            type="button"
            className="fe-cmd-btn"
            disabled={!primarySelected}
            title="Rename selected item (F2)"
            onClick={openRenameDialog}
          >
            <Icon name="rename" size={14} />
            <span className="fe-cmd-label-hide-sm">Rename</span>
          </button>
          <button
            type="button"
            className="fe-cmd-btn is-danger"
            disabled={selectedPaths.length === 0}
            title="Delete selected items (Delete)"
            onClick={() => setDeleteModalOpen(true)}
          >
            <Icon name="trash" size={14} />
            <span className="fe-cmd-label-hide-sm">Delete</span>
          </button>
        </div>

        <div className="fe-ribbon-group">
          <div className="fe-view-seg" role="group" aria-label="View mode">
            <button
              type="button"
              className={"fe-view-seg-btn" + (viewMode === "details" ? " is-active" : "")}
              aria-pressed={viewMode === "details"}
              onClick={() => setViewMode("details")}
            >
              <Icon name="list" size={14} />
              <span className="fe-cmd-label-hide-sm">Details</span>
            </button>
            <button
              type="button"
              className={"fe-view-seg-btn" + (viewMode === "grid" ? " is-active" : "")}
              aria-pressed={viewMode === "grid"}
              onClick={() => setViewMode("grid")}
            >
              <Icon name="grid" size={14} />
              <span className="fe-cmd-label-hide-sm">Grid</span>
            </button>
          </div>

          <button
            type="button"
            className={"fe-cmd-btn" + (showHidden ? " is-active" : "")}
            aria-pressed={showHidden}
            title="Show hidden dotfiles"
            onClick={() => setShowHidden((v) => !v)}
          >
            <Icon name={showHidden ? "eye" : "eyeOff"} size={14} />
            <span className="fe-cmd-label-hide-sm">Hidden</span>
          </button>

          <button
            type="button"
            className={"fe-cmd-btn" + (previewOpen ? " is-active" : "")}
            aria-pressed={previewOpen}
            title="Toggle preview & properties pane"
            onClick={() => setPreviewOpen((v) => !v)}
          >
            <Icon name="sidebar" size={14} />
            <span className="fe-cmd-label-hide-sm">Preview</span>
          </button>

          <button
            type="button"
            className={"fe-cmd-btn" + (rightTab === "ai" && previewOpen ? " is-active" : "")}
            disabled={!activePath || aiMut.loading}
            title="Summarize current folder with AI"
            onClick={handleRunAiSummary}
          >
            <Icon name="sparkles" size={14} />
            <span>{aiMut.loading ? "Analyzing..." : "AI summary"}</span>
          </button>
        </div>
      </div>

      {/* Row 3: 3-Pane Body */}
      <div className="fe-body">
        {sidebarOpen ? (
          <div className="fe-sidebar-backdrop" onClick={() => setSidebarOpen(false)} />
        ) : null}

        {/* Left Sidebar */}
        <aside className={"fe-sidebar" + (sidebarOpen ? " is-drawer-open" : "")} aria-label="Places">
          <div className="fe-side-section">
            <div className="fe-side-heading">Quick access</div>
            {quickAccess.length === 0 ? (
              <div className="fe-side-empty">No quick folders</div>
            ) : (
              quickAccess.map((item) => {
                const active = samePathLoose(activePath, item.path, isWindows);
                return (
                  <button
                    key={item.path}
                    type="button"
                    className={"fe-side-item" + (active ? " is-active" : "")}
                    title={item.path}
                    onClick={() => navigateTo(item.path, true)}
                  >
                    <span className="fe-side-icon">
                      <Icon name={item.iconKind || "Folder"} size={15} />
                    </span>
                    <span className="fe-side-label">{item.label}</span>
                  </button>
                );
              })
            )}
          </div>

          {favorites.length > 0 ? (
            <div className="fe-side-section">
              <div className="fe-side-heading">Pinned</div>
              {favorites.map((fav) => {
                const active = samePathLoose(activePath, fav.path, isWindows);
                return (
                  <div key={fav.id || fav.path} className="fe-side-row">
                    <button
                      type="button"
                      className={"fe-side-item" + (active ? " is-active" : "")}
                      style={{ paddingRight: 28 }}
                      title={fav.path}
                      onClick={() => navigateTo(fav.path, true)}
                    >
                      <span className="fe-side-icon">
                        <Icon name="pinFilled" size={14} />
                      </span>
                      <span className="fe-side-label">{fav.label || fav.path}</span>
                    </button>
                    <button
                      type="button"
                      className="fe-side-unpin"
                      title="Unpin folder"
                      aria-label={`Unpin ${fav.label}`}
                      onClick={(e) => {
                        e.stopPropagation();
                        pinMut.mutate({ path: fav.path, label: fav.label });
                      }}
                    >
                      <Icon name="close" size={12} />
                    </button>
                  </div>
                );
              })}
            </div>
          ) : null}

          <div className="fe-side-section">
            <div className="fe-side-heading">This PC</div>
            {drives.length === 0 ? (
              <div className="fe-side-empty">Loading drives...</div>
            ) : (
              drives.map((drv) => {
                const active = samePathLoose(activePath, drv.path, isWindows);
                return (
                  <button
                    key={drv.path}
                    type="button"
                    className={"fe-side-item" + (active ? " is-active" : "")}
                    title={drv.path}
                    onClick={() => navigateTo(drv.path, true)}
                  >
                    <span className="fe-side-icon">
                      <Icon name="drive" size={15} />
                    </span>
                    <span className="fe-side-label">{drv.label}</span>
                  </button>
                );
              })
            )}
          </div>

          {recentPlaces.length > 0 ? (
            <div className="fe-side-section">
              <div className="fe-side-heading">Recent</div>
              {recentPlaces.slice(0, 8).map((rec) => {
                const active = samePathLoose(activePath, rec.path, isWindows);
                return (
                  <button
                    key={rec.id || rec.path}
                    type="button"
                    className={"fe-side-item" + (active ? " is-active" : "")}
                    title={rec.path}
                    onClick={() => navigateTo(rec.path, true)}
                  >
                    <span className="fe-side-icon">
                      <Icon name="clock" size={14} />
                    </span>
                    <span className="fe-side-label">{rec.label || rec.path}</span>
                  </button>
                );
              })}
            </div>
          ) : null}
        </aside>

        {/* Center File Area */}
        <main className="fe-center">
          {isBusy ? (
            <div className="fe-loading-bar" aria-hidden="true">
              <div className="fe-loading-bar-inner" />
            </div>
          ) : null}

          {dirQuery.error ? (
            <div className="fe-banner is-error" role="alert">
              <div className="fe-banner-text">
                <span>{dirQuery.error.message || "Could not open folder"}</span>
              </div>
              <div className="fe-ribbon-group">
                <button type="button" className="gu-btn gu-btn-sm" onClick={refreshAll}>
                  Retry
                </button>
                {overview.homeDir ? (
                  <button
                    type="button"
                    className="gu-btn gu-btn-sm"
                    onClick={() => navigateTo(overview.homeDir || "", true)}
                  >
                    Go Home
                  </button>
                ) : null}
              </div>
            </div>
          ) : null}

          {deepSearchActive ? (
            <div className="fe-banner">
              <div className="fe-banner-text">
                <Icon name="search" size={14} />
                <span>
                  {deepSearchLoading
                    ? `Searching subfolders in ${activeFolderName}...`
                    : `Found ${visibleEntries.length} ${visibleEntries.length === 1 ? "match" : "matches"} for "${deepSearchData?.query || searchText}"`}
                  {deepSearchData?.truncated ? " (showing first matches)" : ""}
                </span>
              </div>
              <button type="button" className="gu-btn gu-btn-sm" onClick={exitDeepSearch}>
                Back to folder
              </button>
            </div>
          ) : null}

          {!dirQuery.loading && !deepSearchLoading && visibleEntries.length === 0 ? (
            <div className="fe-empty">
              <div className="fe-empty-icon">
                <Icon name={searchText.trim() ? "search" : "Folder"} size={24} />
              </div>
              <div className="fe-empty-title">
                {searchText.trim() ? "No matching items" : "This folder is empty"}
              </div>
              <div className="fe-empty-desc">
                {searchText.trim()
                  ? deepSearchActive
                    ? `Nothing under "${activeFolderName}" matched "${searchText.trim()}".`
                    : `No items in this folder match "${searchText.trim()}". Try Deep search to scan subfolders.`
                  : "Create a new folder or file, or paste items here."}
              </div>
              {searchText.trim() && !deepSearchActive ? (
                <button type="button" className="gu-btn gu-btn-sm" onClick={runDeepSearch}>
                  Run deep search
                </button>
              ) : null}
            </div>
          ) : viewMode === "details" ? (
            <div
              className="fe-scroll"
              onClick={(e) => {
                if (e.target === e.currentTarget) {
                  setSelectedPaths([]);
                  setAnchorPath("");
                }
              }}
            >
              <table className="fe-table" role="grid">
                <thead>
                  <tr>
                    <th className="fe-col-check">
                      <button
                        type="button"
                        className={"fe-checkbox" + (allSelected ? " is-checked" : "")}
                        aria-label={allSelected ? "Clear selection" : "Select all"}
                        onClick={toggleSelectAll}
                      >
                        {allSelected ? <Icon name="check" size={11} /> : null}
                      </button>
                    </th>
                    <th className="fe-col-name">
                      <button
                        type="button"
                        className={"fe-th-btn" + (sortBy === "name" ? " is-sorted" : "")}
                        onClick={() => handleSortClick("name")}
                      >
                        <span>Name</span>
                        <span>{sortArrow("name")}</span>
                      </button>
                    </th>
                    <th className="fe-col-modified">
                      <button
                        type="button"
                        className={"fe-th-btn" + (sortBy === "modifiedAt" ? " is-sorted" : "")}
                        onClick={() => handleSortClick("modifiedAt")}
                      >
                        <span>Modified</span>
                        <span>{sortArrow("modifiedAt")}</span>
                      </button>
                    </th>
                    <th className="fe-col-kind">
                      <button
                        type="button"
                        className={"fe-th-btn" + (sortBy === "kind" ? " is-sorted" : "")}
                        onClick={() => handleSortClick("kind")}
                      >
                        <span>Type</span>
                        <span>{sortArrow("kind")}</span>
                      </button>
                    </th>
                    <th className="fe-col-size">
                      <button
                        type="button"
                        className={"fe-th-btn is-right" + (sortBy === "size" ? " is-sorted" : "")}
                        onClick={() => handleSortClick("size")}
                      >
                        <span>Size</span>
                        <span>{sortArrow("size")}</span>
                      </button>
                    </th>
                  </tr>
                </thead>
                <tbody>
                  {visibleEntries.map((entry) => {
                    const selected = selectedSet.has(entry.path);
                    const isCut = cutSet.has(entry.path);
                    return (
                      <tr
                        key={entry.path}
                        className={"fe-row" + (selected ? " is-selected" : "") + (isCut ? " is-cut" : "")}
                        aria-selected={selected}
                        onClick={(ev) => handleSelectItem(entry, ev)}
                        onDoubleClick={() => activateEntry(entry)}
                      >
                        <td className="fe-cell-check" onClick={(ev) => toggleItemCheckbox(entry, ev)}>
                          <button
                            type="button"
                            className={"fe-checkbox" + (selected ? " is-checked" : "")}
                            aria-label={`Select ${entry.name}`}
                          >
                            {selected ? <Icon name="check" size={11} /> : null}
                          </button>
                        </td>
                        <td>
                          <div className="fe-name-cell">
                            <span className="fe-kind-icon" data-kind={entry.kind || "File"}>
                              <Icon name={entry.isDir ? "Folder" : entry.kind || "File"} size={16} />
                            </span>
                            <div className="fe-name-stack">
                              <span className={"fe-name-text" + (entry.isDir ? " is-dir" : "")}>
                                {entry.name}
                              </span>
                              {deepSearchActive && entry.relativePath ? (
                                <span className="fe-rel-path">{entry.relativePath}</span>
                              ) : null}
                            </div>
                          </div>
                        </td>
                        <td className="fe-cell-meta fe-col-modified">{formatDate(entry.modifiedAt)}</td>
                        <td className="fe-cell-meta fe-col-kind">{entry.kind || "File"}</td>
                        <td className="fe-cell-size">{entry.isDir ? "—" : formatBytes(entry.size)}</td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          ) : (
            <div
              className="fe-scroll"
              onClick={(e) => {
                if (e.target === e.currentTarget) {
                  setSelectedPaths([]);
                  setAnchorPath("");
                }
              }}
            >
              <div className="fe-grid">
                {visibleEntries.map((entry) => {
                  const selected = selectedSet.has(entry.path);
                  const isCut = cutSet.has(entry.path);
                  return (
                    <div
                      key={entry.path}
                      role="button"
                      tabIndex={0}
                      className={"fe-tile" + (selected ? " is-selected" : "") + (isCut ? " is-cut" : "")}
                      title={entry.relativePath || entry.name}
                      onClick={(ev) => handleSelectItem(entry, ev)}
                      onDoubleClick={() => activateEntry(entry)}
                      onKeyDown={(ev) => {
                        if (ev.key === "Enter") {
                          const t = ev.target as HTMLElement | null;
                          if (t && typeof t.closest === "function" && t.closest("button, a")) {
                            return;
                          }
                          ev.preventDefault();
                          ev.stopPropagation();
                          activateEntry(entry);
                        }
                      }}
                    >
                      <button
                        type="button"
                        className={"fe-checkbox fe-tile-check" + (selected ? " is-checked" : "")}
                        aria-label={`Select ${entry.name}`}
                        onClick={(ev) => toggleItemCheckbox(entry, ev)}
                      >
                        {selected ? <Icon name="check" size={11} /> : null}
                      </button>
                      <div className="fe-tile-icon fe-kind-icon" data-kind={entry.kind || "File"}>
                        <Icon name={entry.isDir ? "Folder" : entry.kind || "File"} size={40} />
                      </div>
                      <div className="fe-tile-name">{entry.name}</div>
                      <div className="fe-tile-sub">
                        {entry.isDir ? "Folder" : formatBytes(entry.size)}
                      </div>
                    </div>
                  );
                })}
              </div>
            </div>
          )}
        </main>

        {/* Right Preview & Editor Pane */}
        {previewOpen ? (
          <aside className="fe-preview" aria-label="Preview and details">
            <div className="fe-preview-head">
              <div className="fe-preview-title-wrap">
                {rightTab === "ai" ? (
                  <>
                    <span style={{ color: "var(--fe-brand)", display: "inline-flex" }}>
                      <Icon name="sparkles" size={15} />
                    </span>
                    <span className="fe-preview-title">AI Folder Summary</span>
                  </>
                ) : primarySelected ? (
                  <>
                    <span className="fe-kind-icon" data-kind={primarySelected.kind || "File"}>
                      <Icon name={primarySelected.isDir ? "Folder" : primarySelected.kind || "File"} size={16} />
                    </span>
                    <span className="fe-preview-title" title={primarySelected.name}>
                      {primarySelected.name}
                    </span>
                  </>
                ) : selectedItems.length > 1 ? (
                  <span className="fe-preview-title">{selectedItems.length} items selected</span>
                ) : (
                  <span className="fe-preview-title">{activeFolderName}</span>
                )}
              </div>
              <button
                type="button"
                className="fe-icon-btn"
                title="Close preview pane"
                aria-label="Close preview pane"
                onClick={() => setPreviewOpen(false)}
              >
                <Icon name="close" size={14} />
              </button>
            </div>

            {activeAiSummary || aiMut.loading ? (
              <div className="fe-preview-tabs">
                <button
                  type="button"
                  className={"fe-preview-tab" + (rightTab === "preview" ? " is-active" : "")}
                  onClick={() => setRightTab("preview")}
                >
                  Inspector
                </button>
                <button
                  type="button"
                  className={"fe-preview-tab" + (rightTab === "ai" ? " is-active" : "")}
                  onClick={() => setRightTab("ai")}
                >
                  AI summary
                </button>
              </div>
            ) : null}

            <div className="fe-preview-body">
              {rightTab === "ai" ? (
                <div className="fe-ai-card">
                  <div className="fe-ai-head">
                    <span className="fe-ai-title">
                      <Icon name="sparkles" size={14} />
                      <span>{activeFolderName}</span>
                    </span>
                    <button
                      type="button"
                      className="gu-btn gu-btn-sm"
                      disabled={aiMut.loading}
                      onClick={handleRunAiSummary}
                    >
                      {aiMut.loading ? "Analyzing..." : "Refresh"}
                    </button>
                  </div>
                  {aiMut.loading ? (
                    <div className="fe-ai-text" style={{ color: "var(--fe-muted)" }}>
                      Scanning folder entries and generating organization suggestions...
                    </div>
                  ) : aiBullets.length > 0 ? (
                    <ul className="fe-ai-bullets">
                      {aiBullets.map((line, i) => (
                        <li key={i} className="fe-selectable">{line}</li>
                      ))}
                    </ul>
                  ) : activeAiSummary?.summary ? (
                    <div className="fe-ai-text fe-selectable">{activeAiSummary.summary}</div>
                  ) : (
                    <div className="fe-ai-text" style={{ color: "var(--fe-muted)" }}>
                      Click Refresh to generate an AI overview of this folder.
                    </div>
                  )}
                  {activeAiSummary ? (
                    <div style={{ fontSize: 11, color: "var(--fe-faint)" }}>
                      Analyzed {activeAiSummary.analyzedCount} of {activeAiSummary.itemCount} items
                    </div>
                  ) : null}
                </div>
              ) : primarySelected ? (
                <>
                  {!primarySelected.isDir ? (
                    previewLoading ? (
                      <div className="fe-binary-card">
                        <div style={{ fontSize: 12.5 }}>Loading preview...</div>
                      </div>
                    ) : previewError ? (
                      <div className="fe-binary-card" style={{ color: "var(--fe-danger)" }}>
                        <div style={{ fontSize: 12.5 }}>{previewError}</div>
                      </div>
                    ) : previewData?.kind === "image" && previewData.dataUrl ? (
                      <div className="fe-image-stage">
                        <img
                          src={previewData.dataUrl}
                          alt={previewData.name}
                          onLoad={(e) => {
                            const img = e.currentTarget;
                            if (img && img.naturalWidth > 0) {
                              setImageDims({ w: img.naturalWidth, h: img.naturalHeight });
                            }
                          }}
                        />
                        {imageDims ? (
                          <div className="fe-image-dims">
                            {imageDims.w} × {imageDims.h} px
                          </div>
                        ) : null}
                      </div>
                    ) : previewData?.kind === "text" ? (
                      <div className="fe-code-card">
                        <div className="fe-code-bar">
                          <span>
                            {editorDirty ? <span className="fe-dirty-dot" /> : null}
                            {previewData.ext ? previewData.ext.slice(1).toUpperCase() : "TEXT"} ·{" "}
                            {Number(previewData.lineCount || 0)} lines
                          </span>
                          <div className="fe-ribbon-group">
                            {editingText ? (
                              <>
                                <button
                                  type="button"
                                  className="gu-btn-ghost gu-btn-sm"
                                  onClick={() => {
                                    setEditingText(false);
                                    setEditorDraft(previewData.content || "");
                                    setEditorDirty(false);
                                  }}
                                >
                                  Cancel
                                </button>
                                <button
                                  type="button"
                                  className="gu-btn-primary gu-btn-sm"
                                  disabled={saveFileMut.loading}
                                  onClick={handleSaveEditor}
                                >
                                  <Icon name="save" size={12} />
                                  <span>{saveFileMut.loading ? "Saving..." : "Save"}</span>
                                </button>
                              </>
                            ) : (
                              <button
                                type="button"
                                className="gu-btn gu-btn-sm"
                                onClick={() => {
                                  setEditorDraft(previewData.content || "");
                                  setEditorDirty(false);
                                  setEditingText(true);
                                }}
                              >
                                <Icon name="rename" size={12} />
                                <span>Edit</span>
                              </button>
                            )}
                          </div>
                        </div>
                        {editingText ? (
                          <textarea
                            className="fe-code-editor"
                            aria-label={`Edit ${previewData.name}`}
                            spellCheck={false}
                            value={editorDraft}
                            onChange={(e) => {
                              setEditorDraft(e.target.value);
                              setEditorDirty(e.target.value !== (previewData.content || ""));
                            }}
                          />
                        ) : (
                          <pre className="fe-code-pre">{previewData.content || "(empty file)"}</pre>
                        )}
                      </div>
                    ) : (
                      <div className="fe-binary-card">
                        <span className="fe-kind-icon" data-kind={primarySelected.kind || "File"}>
                          <Icon name={primarySelected.kind || "File"} size={32} />
                        </span>
                        <div style={{ fontSize: 12.5 }}>
                          {previewData?.message || "Preview unavailable for this file type"}
                        </div>
                      </div>
                    )
                  ) : (
                    <div className="fe-binary-card">
                      <span className="fe-kind-icon" data-kind="Folder">
                        <Icon name="Folder" size={36} />
                      </span>
                      <div style={{ fontWeight: 500, color: "var(--fe-fg)" }}>{primarySelected.name}</div>
                      <div className="fe-ribbon-group" style={{ marginTop: 4 }}>
                        <button
                          type="button"
                          className="gu-btn-primary gu-btn-sm"
                          onClick={() => navigateTo(primarySelected.path, true)}
                        >
                          Open folder
                        </button>
                        <button
                          type="button"
                          className="gu-btn gu-btn-sm"
                          onClick={() => pinMut.mutate({ path: primarySelected.path, label: primarySelected.name })}
                        >
                          Pin
                        </button>
                      </div>
                    </div>
                  )}

                  {/* Properties Card */}
                  <div className="fe-props-card">
                    <div className="fe-props-head">Properties</div>
                    <div className="fe-prop-row">
                      <span className="fe-prop-k">Type</span>
                      <span className="fe-prop-v">
                        {primarySelected.kind || "File"}
                        {primarySelected.ext ? ` (${primarySelected.ext})` : ""}
                      </span>
                    </div>
                    {!primarySelected.isDir ? (
                      <div className="fe-prop-row">
                        <span className="fe-prop-k">Size</span>
                        <span className="fe-prop-v">{formatBytes(primarySelected.size)}</span>
                      </div>
                    ) : null}
                    <div className="fe-prop-row">
                      <span className="fe-prop-k">Modified</span>
                      <span className="fe-prop-v">{formatDate(primarySelected.modifiedAt)}</span>
                    </div>
                    <div className="fe-prop-path-wrap">
                      <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between" }}>
                        <span className="fe-prop-k" style={{ fontSize: 12 }}>Full path</span>
                        <button
                          type="button"
                          className="gu-btn-ghost gu-btn-sm"
                          onClick={() => handleCopyPath(primarySelected.path)}
                        >
                          <Icon name="copy" size={12} />
                          <span>Copy path</span>
                        </button>
                      </div>
                      <div className="fe-prop-path fe-selectable">{primarySelected.path}</div>
                    </div>
                  </div>

                  {/* Quick Actions */}
                  <div className="fe-ribbon-group" style={{ justifyContent: "space-between" }}>
                    <button type="button" className="gu-btn gu-btn-sm" onClick={openRenameDialog}>
                      Rename
                    </button>
                    {deepSearchActive && primarySelected.parentPath ? (
                      <button
                        type="button"
                        className="gu-btn gu-btn-sm"
                        onClick={() => navigateTo(primarySelected.parentPath || "", true)}
                      >
                        Open folder
                      </button>
                    ) : null}
                    <ConfirmButton
                      size="sm"
                      tone="danger"
                      label="Delete"
                      confirmLabel="Delete now"
                      onConfirm={() => deleteMut.mutate({ paths: [primarySelected.path] })}
                    />
                  </div>
                </>
              ) : selectedItems.length > 1 ? (
                <div className="fe-props-card">
                  <div className="fe-props-head">Selection</div>
                  <div className="fe-prop-row">
                    <span className="fe-prop-k">Selected</span>
                    <span className="fe-prop-v">{selectedItems.length} items</span>
                  </div>
                  <div className="fe-prop-row">
                    <span className="fe-prop-k">Total size</span>
                    <span className="fe-prop-v">{formatBytes(selectedBytes)}</span>
                  </div>
                  <div className="fe-prop-row">
                    <span className="fe-prop-k">Folders</span>
                    <span className="fe-prop-v">
                      {selectedItems.filter((it) => it.isDir).length}
                    </span>
                  </div>
                  <div className="fe-prop-row">
                    <span className="fe-prop-k">Files</span>
                    <span className="fe-prop-v">
                      {selectedItems.filter((it) => !it.isDir).length}
                    </span>
                  </div>
                </div>
              ) : (
                <>
                  <div className="fe-props-card">
                    <div className="fe-props-head">Current folder</div>
                    <div className="fe-prop-row">
                      <span className="fe-prop-k">Items</span>
                      <span className="fe-prop-v">{Number(dirData.stats?.total || 0)}</span>
                    </div>
                    <div className="fe-prop-row">
                      <span className="fe-prop-k">Folders</span>
                      <span className="fe-prop-v">{Number(dirData.stats?.folders || 0)}</span>
                    </div>
                    <div className="fe-prop-row">
                      <span className="fe-prop-k">Files</span>
                      <span className="fe-prop-v">{Number(dirData.stats?.files || 0)}</span>
                    </div>
                    <div className="fe-prop-row">
                      <span className="fe-prop-k">Size</span>
                      <span className="fe-prop-v">{formatBytes(totalBytes)}</span>
                    </div>
                    {activePath ? (
                      <div className="fe-prop-path-wrap">
                        <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between" }}>
                          <span className="fe-prop-k" style={{ fontSize: 12 }}>Location</span>
                          <button
                            type="button"
                            className="gu-btn-ghost gu-btn-sm"
                            onClick={() => handleCopyPath(activePath)}
                          >
                            <Icon name="copy" size={12} />
                            <span>Copy path</span>
                          </button>
                        </div>
                        <div className="fe-prop-path fe-selectable">{activePath}</div>
                      </div>
                    ) : null}
                  </div>
                  <div className="fe-binary-card">
                    <div style={{ fontSize: 12.5 }}>Select any file to preview or edit inline.</div>
                    <button
                      type="button"
                      className="gu-btn gu-btn-sm"
                      disabled={!activePath || aiMut.loading}
                      onClick={handleRunAiSummary}
                    >
                      <Icon name="sparkles" size={13} />
                      <span>{aiMut.loading ? "Analyzing..." : "AI folder summary"}</span>
                    </button>
                  </div>
                </>
              )}
            </div>
          </aside>
        ) : null}
      </div>

      {/* Row 4: Bottom Status Bar */}
      <footer className="fe-statusbar">
        <div className="fe-status-group">
          <span>
            {visibleEntries.length} {visibleEntries.length === 1 ? "item" : "items"}
          </span>
          {selectedItems.length > 0 ? (
            <>
              <span className="fe-status-sep">·</span>
              <span>
                {selectedItems.length} selected
                {selectedBytes > 0 ? ` (${formatBytes(selectedBytes)})` : ""}
              </span>
            </>
          ) : totalBytes > 0 ? (
            <>
              <span className="fe-status-sep">·</span>
              <span>{formatBytes(totalBytes)}</span>
            </>
          ) : null}
          {showHidden ? (
            <>
              <span className="fe-status-sep">·</span>
              <span>Hidden visible</span>
            </>
          ) : null}
        </div>

        <div className="fe-status-group">
          {clipboard && clipboard.paths.length > 0 ? (
            <span className="fe-clip-chip">
              <span>
                Clipboard: {clipboard.paths.length} {clipboard.mode === "cut" ? "cut" : "copied"}
              </span>
              <button
                type="button"
                className="fe-clip-clear"
                title="Clear clipboard"
                aria-label="Clear clipboard"
                onClick={() => setClipboard(null)}
              >
                ×
              </button>
            </span>
          ) : (
            <span>{dirData.truncated ? "Showing first 1,500 items" : activeFolderName}</span>
          )}
        </div>
      </footer>

      {/* New Folder Modal */}
      <Modal
        open={folderModalOpen}
        title="New folder"
        subtitle={activePath}
        width={420}
        onClose={() => setFolderModalOpen(false)}
        footer={
          <>
            <button type="button" className="gu-btn" onClick={() => setFolderModalOpen(false)}>
              Cancel
            </button>
            <button
              type="button"
              className="gu-btn-primary"
              disabled={!folderNameDraft.trim() || createFolderMut.loading}
              onClick={() => createFolderMut.mutate({ parent: activePath, name: folderNameDraft.trim() })}
            >
              {createFolderMut.loading ? "Creating..." : "Create"}
            </button>
          </>
        }
      >
        <form
          className="fe-modal-stack"
          onSubmit={(e) => {
            e.preventDefault();
            if (folderNameDraft.trim() && !createFolderMut.loading) {
              createFolderMut.mutate({ parent: activePath, name: folderNameDraft.trim() });
            }
          }}
        >
          <div>
            <label className="fe-modal-label" htmlFor="fe-new-folder-input">
              Folder name
            </label>
            <input
              id="fe-new-folder-input"
              type="text"
              className="gu-input"
              autoFocus
              placeholder="e.g. Assets"
              value={folderNameDraft}
              onChange={(e) => setFolderNameDraft(e.target.value)}
            />
          </div>
        </form>
      </Modal>

      {/* New File Modal */}
      <Modal
        open={fileModalOpen}
        title="New file"
        subtitle={activePath}
        width={480}
        onClose={() => setFileModalOpen(false)}
        footer={
          <>
            <button type="button" className="gu-btn" onClick={() => setFileModalOpen(false)}>
              Cancel
            </button>
            <button
              type="button"
              className="gu-btn-primary"
              disabled={!fileNameDraft.trim() || createFileMut.loading}
              onClick={() =>
                createFileMut.mutate({
                  parent: activePath,
                  name: fileNameDraft.trim(),
                  content: fileContentDraft,
                })
              }
            >
              {createFileMut.loading ? "Creating..." : "Create file"}
            </button>
          </>
        }
      >
        <form
          className="fe-modal-stack"
          onSubmit={(e) => {
            e.preventDefault();
            if (fileNameDraft.trim() && !createFileMut.loading) {
              createFileMut.mutate({
                parent: activePath,
                name: fileNameDraft.trim(),
                content: fileContentDraft,
              });
            }
          }}
        >
          <div>
            <label className="fe-modal-label" htmlFor="fe-new-file-input">
              File name
            </label>
            <input
              id="fe-new-file-input"
              type="text"
              className="gu-input"
              autoFocus
              placeholder="e.g. notes.md"
              value={fileNameDraft}
              onChange={(e) => setFileNameDraft(e.target.value)}
            />
          </div>
          <div>
            <label className="fe-modal-label" htmlFor="fe-new-file-content">
              Initial content (optional)
            </label>
            <textarea
              id="fe-new-file-content"
              className="gu-textarea gu-mono"
              rows={5}
              placeholder="Optional starter text..."
              value={fileContentDraft}
              onChange={(e) => setFileContentDraft(e.target.value)}
            />
          </div>
        </form>
      </Modal>

      {/* Rename Modal */}
      <Modal
        open={renameModalOpen}
        title="Rename item"
        subtitle={renameTarget ? renameTarget.name : ""}
        width={420}
        onClose={() => setRenameModalOpen(false)}
        footer={
          <>
            <button type="button" className="gu-btn" onClick={() => setRenameModalOpen(false)}>
              Cancel
            </button>
            <button
              type="button"
              className="gu-btn-primary"
              disabled={!renameTarget || !renameDraft.trim() || renameMut.loading}
              onClick={() => {
                if (renameTarget && renameDraft.trim()) {
                  renameMut.mutate({ from: renameTarget.path, newName: renameDraft.trim() });
                }
              }}
            >
              {renameMut.loading ? "Renaming..." : "Rename"}
            </button>
          </>
        }
      >
        <form
          className="fe-modal-stack"
          onSubmit={(e) => {
            e.preventDefault();
            if (renameTarget && renameDraft.trim() && !renameMut.loading) {
              renameMut.mutate({ from: renameTarget.path, newName: renameDraft.trim() });
            }
          }}
        >
          <div>
            <label className="fe-modal-label" htmlFor="fe-rename-input">
              New name
            </label>
            <input
              id="fe-rename-input"
              type="text"
              className="gu-input"
              autoFocus
              value={renameDraft}
              onChange={(e) => setRenameDraft(e.target.value)}
            />
          </div>
        </form>
      </Modal>

      {/* Delete Confirmation Modal */}
      <Modal
        open={deleteModalOpen}
        title={`Delete ${selectedItems.length} ${selectedItems.length === 1 ? "item" : "items"}?`}
        subtitle="This permanently removes the selected files or folders from disk."
        width={440}
        onClose={() => setDeleteModalOpen(false)}
        footer={
          <>
            <button type="button" className="gu-btn" onClick={() => setDeleteModalOpen(false)}>
              Cancel
            </button>
            <button
              type="button"
              className="gu-btn app-btn-danger"
              disabled={selectedPaths.length === 0 || deleteMut.loading}
              onClick={() => deleteMut.mutate({ paths: selectedPaths })}
            >
              {deleteMut.loading ? "Deleting..." : "Delete permanently"}
            </button>
          </>
        }
      >
        <div className="fe-modal-stack">
          <ul className="fe-delete-list">
            {selectedItems.slice(0, 8).map((it) => (
              <li key={it.path}>
                {it.name} {it.isDir ? "(folder)" : ""}
              </li>
            ))}
            {selectedItems.length > 8 ? (
              <li style={{ color: "var(--fe-muted)" }}>
                ...and {selectedItems.length - 8} more
              </li>
            ) : null}
          </ul>
        </div>
      </Modal>

      <AppToaster position="bottom-right" />
    </div>
  );
}
