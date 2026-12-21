import { createApp } from "indirect:app";

const app = createApp();

const favoritesCol = app.db.collection("favorites");
const recentCol = app.db.collection("recent");

const MAX_RECENT = 12;
const MAX_TEXT_PREVIEW_BYTES = 256 * 1024;
const MAX_IMAGE_PREVIEW_BYTES = 4 * 1024 * 1024;
const MAX_COPY_DEPTH = 48;

const IMAGE_MIME = {
  ".png": "image/png",
  ".jpg": "image/jpeg",
  ".jpeg": "image/jpeg",
  ".gif": "image/gif",
  ".webp": "image/webp",
  ".bmp": "image/bmp",
  ".ico": "image/x-icon",
};

const IMAGE_EXTS = new Set([
  ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".bmp", ".ico", ".avif", ".tif", ".tiff", ".heic",
]);
const MARKDOWN_EXTS = new Set([".md", ".mdx", ".markdown"]);
const JSON_EXTS = new Set([".json", ".jsonc", ".jsonl"]);
const CODE_EXTS = new Set([
  ".js", ".mjs", ".cjs", ".jsx", ".ts", ".tsx", ".go", ".py", ".rs", ".c", ".cc", ".cpp", ".h", ".hpp",
  ".java", ".kt", ".kts", ".swift", ".cs", ".rb", ".php", ".sh", ".bash", ".zsh", ".fish", ".ps1",
  ".bat", ".cmd", ".html", ".htm", ".css", ".scss", ".sass", ".less", ".xml", ".yaml", ".yml",
  ".toml", ".ini", ".cfg", ".conf", ".env", ".sql", ".graphql", ".gql", ".proto", ".vue", ".svelte",
  ".lua", ".r", ".zig", ".dart", ".scala", ".ex", ".exs", ".erl", ".clj", ".hs", ".ml", ".nix",
  ".tf", ".hcl", ".dockerfile", ".makefile", ".gradle", ".cmake", ".mk",
]);
const DOCUMENT_EXTS = new Set([
  ".txt", ".rtf", ".pdf", ".doc", ".docx", ".odt", ".pages", ".log", ".tex", ".rst", ".adoc",
]);
const SPREADSHEET_EXTS = new Set([".csv", ".tsv", ".xls", ".xlsx", ".ods", ".numbers"]);
const ARCHIVE_EXTS = new Set([".zip", ".tar", ".gz", ".tgz", ".bz2", ".xz", ".7z", ".rar", ".zst", ".lz4"]);
const AUDIO_EXTS = new Set([".mp3", ".wav", ".flac", ".ogg", ".m4a", ".aac", ".opus", ".wma", ".aiff"]);
const VIDEO_EXTS = new Set([".mp4", ".mkv", ".webm", ".mov", ".avi", ".wmv", ".m4v", ".flv", ".mpeg", ".mpg"]);
const EXEC_EXTS = new Set([
  ".exe", ".msi", ".dll", ".so", ".dylib", ".app", ".dmg", ".pkg", ".deb", ".rpm", ".appimage", ".bin", ".wasm",
]);

const TEXT_FILENAMES = new Set([
  "makefile", "dockerfile", "license", "readme", "changelog", "authors", "contributing",
  "procfile", "gemfile", "rakefile", "justfile", "vagrantfile", "cmakelists.txt",
  ".gitignore", ".gitattributes", ".gitmodules", ".editorconfig", ".npmrc", ".nvmrc",
  ".prettierrc", ".eslintrc", ".dockerignore", ".env", ".env.local", ".env.example",
  ".bashrc", ".zshrc", ".profile", ".bash_profile",
]);

const NOISY_SEARCH_DIRS = new Set([".git", "node_modules", ".next", ".nuxt", "__pycache__", ".cache"]);
const MAX_LISTDIR_COPY_LIMIT = 5000;

let cachedStaticEnv = null;

function getStaticEnv() {
  if (cachedStaticEnv) return cachedStaticEnv;
  const home = String(app.files.homeDir() || "").trim();
  const appData = String(app.files.appDataDir() || "").trim();
  let isWin = /^[A-Za-z]:[\\/]/.test(home) || /^[A-Za-z]:[\\/]/.test(appData);
  if (!isWin && !home.startsWith("/") && !appData.startsWith("/")) {
    const roots = app.files.roots() || [];
    isWin = roots.some((r) => r && typeof r.path === "string" && /^[A-Za-z]:[\\/]/.test(r.path));
  }
  cachedStaticEnv = { home, appData, isWin, sep: isWin ? "\\" : "/" };
  return cachedStaticEnv;
}

function collapseSegments(parts, clampAtRoot) {
  const stack = [];
  for (const part of parts) {
    if (!part || part === ".") continue;
    if (part === "..") {
      if (stack.length > 0 && stack[stack.length - 1] !== "..") {
        stack.pop();
      } else if (!clampAtRoot) {
        stack.push("..");
      }
      continue;
    }
    stack.push(part);
  }
  return stack;
}

function isUncRootPath(clean) {
  return /^\\\\[^\\]+\\[^\\]+$/.test(clean);
}

function normalizePath(raw, isWin) {
  let s = String(raw || "").trim();
  if (!s) return "";

  if (isWin) {
    s = s.replace(/\//g, "\\");
    if (s.startsWith("\\\\")) {
      const rest = s.slice(2).split(/\\+/).filter(Boolean);
      if (rest.length === 0) return "\\\\";
      if (rest.length === 1) return "\\\\" + rest[0];
      const uncRoot = "\\\\" + rest[0] + "\\" + rest[1];
      const tail = collapseSegments(rest.slice(2), true);
      return tail.length > 0 ? uncRoot + "\\" + tail.join("\\") : uncRoot;
    }
    if (/^[a-zA-Z]:/.test(s)) {
      const driveRoot = s[0].toUpperCase() + ":\\";
      const tail = collapseSegments(s.slice(2).split(/\\+/), true);
      return tail.length > 0 ? driveRoot + tail.join("\\") : driveRoot;
    }
    const isRootRel = s.startsWith("\\");
    const stack = collapseSegments(s.split(/\\+/), isRootRel);
    if (isRootRel) {
      return "\\" + stack.join("\\");
    }
    return stack.length > 0 ? stack.join("\\") : ".";
  }

  s = s.replace(/\\/g, "/");
  const isAbs = s.startsWith("/");
  const stack = collapseSegments(s.split(/\/+/), isAbs);
  if (isAbs) {
    return "/" + stack.join("/");
  }
  return stack.length > 0 ? stack.join("/") : ".";
}

function resolveInputPath(raw, env) {
  const s = String(raw || "").trim();
  if (!s) {
    if (env.home) return normalizePath(env.home, env.isWin);
    const roots = app.files.roots() || [];
    const nonApp = roots.find((r) => r && r.path && !samePath(r.path, env.appData, env.isWin));
    if (nonApp) return normalizePath(nonApp.path, env.isWin);
    return normalizePath(env.appData || (env.isWin ? "C:\\" : "/"), env.isWin);
  }
  if (s === "~" && env.home) {
    return normalizePath(env.home, env.isWin);
  }
  if ((s.startsWith("~/") || s.startsWith("~\\")) && env.home) {
    return joinPath(env.home, s.slice(2), env.isWin);
  }
  return normalizePath(s, env.isWin);
}

function samePath(a, b, isWin) {
  const na = normalizePath(a, isWin);
  const nb = normalizePath(b, isWin);
  if (!na || !nb) return false;
  return isWin ? na.toLowerCase() === nb.toLowerCase() : na === nb;
}

function isSameOrSubPath(parent, candidate, isWin) {
  const p = normalizePath(parent, isWin);
  const c = normalizePath(candidate, isWin);
  if (!p || !c) return false;
  const cmpP = isWin ? p.toLowerCase() : p;
  const cmpC = isWin ? c.toLowerCase() : c;
  if (cmpP === cmpC) return true;
  const sep = isWin ? "\\" : "/";
  const prefix = cmpP.endsWith(sep) ? cmpP : cmpP + sep;
  return cmpC.startsWith(prefix);
}

function joinPath(parent, child, isWin) {
  const sep = isWin ? "\\" : "/";
  const p = normalizePath(parent, isWin);
  const c = String(child || "")
    .replace(/[\\/]+/g, sep)
    .replace(new RegExp("^\\" + sep + "+|\\" + sep + "+$", "g"), "");
  if (!p) return c;
  if (!c) return p;
  return p.endsWith(sep) ? p + c : p + sep + c;
}

function dirnamePath(p, isWin) {
  const clean = normalizePath(p, isWin);
  if (!clean) return "";
  if (isWin) {
    if (/^[A-Za-z]:\\$/.test(clean)) return "";
    if (isUncRootPath(clean) || /^\\\\[^\\]*$/.test(clean)) return "";
    const idx = clean.lastIndexOf("\\");
    if (idx < 0) return "";
    if (idx === 2 && /^[A-Za-z]:\\/.test(clean)) return clean.slice(0, 3);
    return clean.slice(0, idx);
  }
  if (clean === "/") return "";
  const idx = clean.lastIndexOf("/");
  if (idx <= 0) return "/";
  return clean.slice(0, idx);
}

function basenamePath(p, isWin) {
  const clean = normalizePath(p, isWin);
  if (!clean) return "";
  if (isWin) {
    if (/^[A-Za-z]:\\$/.test(clean)) return clean.slice(0, 2);
    if (isUncRootPath(clean)) return clean;
    const idx = clean.lastIndexOf("\\");
    return idx >= 0 ? clean.slice(idx + 1) : clean;
  }
  if (clean === "/") return "/";
  const idx = clean.lastIndexOf("/");
  return idx >= 0 ? clean.slice(idx + 1) : clean;
}

function buildBreadcrumbs(p, isWin) {
  const clean = normalizePath(p, isWin);
  if (!clean) return [];
  if (isWin && clean.startsWith("\\\\")) {
    const uncMatch = clean.match(/^(\\\\[^\\]+\\[^\\]+)(?:\\(.*))?$/);
    if (!uncMatch) {
      return [{ label: clean, path: clean }];
    }
    const uncRoot = uncMatch[1];
    const out = [{ label: uncRoot, path: uncRoot }];
    const tail = uncMatch[2] || "";
    if (!tail) return out;
    const parts = tail.split("\\").filter(Boolean);
    let acc = uncRoot;
    for (const seg of parts) {
      acc += "\\" + seg;
      out.push({ label: seg, path: acc });
    }
    return out;
  }
  if (isWin && /^[A-Za-z]:\\/.test(clean)) {
    const driveLabel = clean.slice(0, 2);
    const driveRoot = clean.slice(0, 3);
    const out = [{ label: driveLabel, path: driveRoot }];
    const tail = clean.slice(3);
    if (!tail) return out;
    const parts = tail.split("\\").filter(Boolean);
    let acc = driveRoot;
    for (const seg of parts) {
      acc = acc.endsWith("\\") ? acc + seg : acc + "\\" + seg;
      out.push({ label: seg, path: acc });
    }
    return out;
  }
  const out = [{ label: "/", path: "/" }];
  const parts = clean.split("/").filter(Boolean);
  let acc = "";
  for (const seg of parts) {
    acc += "/" + seg;
    out.push({ label: seg, path: acc });
  }
  return out;
}

function isProtectedRoot(p, env) {
  const clean = normalizePath(p, env.isWin);
  if (!clean) return true;
  if (env.isWin && (/^[A-Za-z]:\\$/.test(clean) || isUncRootPath(clean))) return true;
  if (!env.isWin && clean === "/") return true;
  if (env.home && samePath(clean, env.home, env.isWin)) return true;
  return false;
}

function pathDocId(p, isWin) {
  const clean = normalizePath(p, isWin);
  const key = isWin ? clean.toLowerCase() : clean;
  return "p:" + encodeURIComponent(key);
}

function extractExt(name) {
  const s = String(name || "");
  const dot = s.lastIndexOf(".");
  if (dot <= 0 || dot === s.length - 1) return "";
  return s.slice(dot).toLowerCase();
}

function classifyFile(name, isDir) {
  if (isDir) return { ext: "", kind: "Folder" };
  const ext = extractExt(name);
  const lower = String(name || "").toLowerCase();

  if (IMAGE_EXTS.has(ext)) return { ext, kind: "Image" };
  if (MARKDOWN_EXTS.has(ext)) return { ext, kind: "Markdown" };
  if (JSON_EXTS.has(ext)) return { ext, kind: "JSON" };
  if (CODE_EXTS.has(ext) || TEXT_FILENAMES.has(lower) || lower.startsWith(".env.")) {
    return { ext, kind: "Code" };
  }
  if (SPREADSHEET_EXTS.has(ext)) return { ext, kind: "Spreadsheet" };
  if (DOCUMENT_EXTS.has(ext)) return { ext, kind: "Document" };
  if (ARCHIVE_EXTS.has(ext)) return { ext, kind: "Archive" };
  if (AUDIO_EXTS.has(ext)) return { ext, kind: "Audio" };
  if (VIDEO_EXTS.has(ext)) return { ext, kind: "Video" };
  if (EXEC_EXTS.has(ext)) return { ext, kind: "Executable" };
  return { ext, kind: "File" };
}

function isTextPreviewable(name, ext, kind) {
  if (kind === "Code" || kind === "Markdown" || kind === "JSON") return true;
  if (ext === ".txt" || ext === ".log" || ext === ".csv" || ext === ".tsv" || ext === ".svg" || ext === ".rtf" || ext === ".tex" || ext === ".rst" || ext === ".adoc") {
    return true;
  }
  const lower = String(name || "").toLowerCase();
  return TEXT_FILENAMES.has(lower) || lower.startsWith(".env.");
}

function validateSingleName(rawName, isWin) {
  const name = String(rawName || "").trim();
  if (!name) throw new Error("Name cannot be empty");
  if (name === "." || name === "..") throw new Error("Invalid name");
  if (name.includes("/") || name.includes("\\") || name.includes("\u0000")) {
    throw new Error("Name cannot contain path separators");
  }
  if (isWin && /[<>:"|?*]/.test(name)) {
    throw new Error('Name cannot contain < > : " | ? *');
  }
  if (name.length > 255) {
    throw new Error("Name is too long");
  }
  return name;
}

function naturalCompare(a, b) {
  const sa = String(a || "").toLowerCase();
  const sb = String(b || "").toLowerCase();
  if (sa === sb) return 0;
  const ta = sa.match(/\d+|\D+/g) || [sa];
  const tb = sb.match(/\d+|\D+/g) || [sb];
  const len = Math.min(ta.length, tb.length);
  for (let i = 0; i < len; i++) {
    if (ta[i] === tb[i]) continue;
    const da = /^\d+$/.test(ta[i]);
    const db = /^\d+$/.test(tb[i]);
    if (da && db) {
      const na = Number(ta[i]);
      const nb = Number(tb[i]);
      if (na !== nb) return na - nb;
    }
    return ta[i] < tb[i] ? -1 : 1;
  }
  return ta.length - tb.length;
}

function formatBytesText(bytes) {
  const n = Number(bytes || 0);
  if (!Number.isFinite(n) || n < 0) return "0 B";
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  if (n < 1024 * 1024 * 1024) return `${(n / (1024 * 1024)).toFixed(1)} MB`;
  return `${(n / (1024 * 1024 * 1024)).toFixed(2)} GB`;
}

async function listFavorites() {
  const docs = await favoritesCol.find({}, "pinnedAt", true, 50, 0);
  return (Array.isArray(docs) ? docs : []).map((d) => ({
    id: String(d.id || ""),
    path: String(d.path || ""),
    label: String(d.label || ""),
    pinnedAt: Number(d.pinnedAt || 0),
  }));
}

async function listRecent() {
  const docs = await recentCol.find({}, "visitedAt", true, MAX_RECENT, 0);
  return (Array.isArray(docs) ? docs : []).map((d) => ({
    id: String(d.id || ""),
    path: String(d.path || ""),
    label: String(d.label || ""),
    visitedAt: Number(d.visitedAt || 0),
  }));
}

async function recordRecentVisit(targetPath, env) {
  try {
    const id = pathDocId(targetPath, env.isWin);
    const label = basenamePath(targetPath, env.isWin) || targetPath;
    await recentCol.put(id, {
      path: targetPath,
      label,
      visitedAt: Date.now(),
    });
    const all = await recentCol.find({}, "visitedAt", true, 100, 0);
    if (Array.isArray(all) && all.length > MAX_RECENT) {
      for (let i = MAX_RECENT; i < all.length; i++) {
        if (all[i] && all[i].id) {
          await recentCol.remove(all[i].id);
        }
      }
    }
  } catch (_) {
    // Non-fatal: browsing still succeeds if recent persistence fails.
  }
}

async function resolveCollisionFreeDest(targetDir, baseName, isDir, isWin) {
  const first = joinPath(targetDir, baseName, isWin);
  if (!(await app.files.exists(first))) {
    return { path: first, name: baseName };
  }

  let stem = baseName;
  let ext = "";
  if (!isDir) {
    const dot = baseName.lastIndexOf(".");
    if (dot > 0 && dot < baseName.length - 1) {
      stem = baseName.slice(0, dot);
      ext = baseName.slice(dot);
    }
  }

  for (let n = 1; n <= 999; n++) {
    const candidateName = n === 1 ? `${stem} (copy)${ext}` : `${stem} (copy ${n})${ext}`;
    const candidatePath = joinPath(targetDir, candidateName, isWin);
    if (!(await app.files.exists(candidatePath))) {
      return { path: candidatePath, name: candidateName };
    }
  }
  throw new Error(`Could not find an available destination name for ${baseName}`);
}

function isExdevError(err) {
  if (!err) return false;
  if (typeof err.code === "string" && err.code === "EXDEV") return true;
  const msg = err.message ? String(err.message) : String(err);
  return /\bEXDEV\b|cross-device|not the same device|different disk drive/i.test(msg);
}

async function copyRecursive(src, dst, isWin, depth = 0, visited = new Set(), opts = {}) {
  if (depth > MAX_COPY_DEPTH) {
    throw new Error("Maximum folder nesting depth exceeded during copy");
  }
  const st = await app.files.stat(src);
  if (!st || !st.exists) {
    throw new Error(`Source not found: ${src}`);
  }
  const canonSrc = normalizePath(st.path || src, isWin);
  if (!st.isDir) {
    if (st.isFile === false) {
      throw new Error(`Cannot copy special file: ${src}`);
    }
    await app.files.copy(src, dst);
    return { truncated: false };
  }
  if (isSameOrSubPath(src, dst, isWin) || isSameOrSubPath(canonSrc, dst, isWin)) {
    throw new Error("Cannot copy a folder into itself");
  }
  const visitKey = isWin ? canonSrc.toLowerCase() : canonSrc;
  if (visited.has(visitKey)) {
    throw new Error(`Symlink cycle detected during copy at ${src}`);
  }
  visited.add(visitKey);
  try {
    await app.files.mkdir(dst);
    const children = await app.files.listDir(src, { recursive: false, limit: MAX_LISTDIR_COPY_LIMIT });
    let truncated = Array.isArray(children) && children.length >= MAX_LISTDIR_COPY_LIMIT;
    if (truncated && opts && opts.requireComplete) {
      throw new Error(`Directory has too many items to move safely across devices: ${src}`);
    }
    for (const child of children) {
      const childDst = joinPath(dst, child.name, isWin);
      const subRes = await copyRecursive(child.path, childDst, isWin, depth + 1, visited, opts);
      if (subRes && subRes.truncated) {
        truncated = true;
        if (opts && opts.requireComplete) {
          throw new Error(`Subdirectory listing truncated during cross-device move: ${child.path}`);
        }
      }
    }
    return { truncated };
  } finally {
    visited.delete(visitKey);
  }
}

app.rpc("getOverview", async () => {
  const env = getStaticEnv();
  const roots = app.files.roots() || [];
  const quickAccess = [];

  let homeAccessible = false;
  if (env.home) {
    try {
      homeAccessible = Boolean(await app.files.exists(env.home));
    } catch (_) {
      homeAccessible = false;
    }
  }

  if (homeAccessible) {
    const homeNorm = normalizePath(env.home, env.isWin);
    quickAccess.push({ label: "Home", path: homeNorm, iconKind: "home" });

    const standardFolders = [
      { label: "Desktop", sub: "Desktop", iconKind: "desktop" },
      { label: "Documents", sub: "Documents", iconKind: "documents" },
      { label: "Downloads", sub: "Downloads", iconKind: "downloads" },
      { label: "Pictures", sub: "Pictures", iconKind: "pictures" },
      { label: "Music", sub: "Music", iconKind: "music" },
      { label: "Videos", sub: "Videos", iconKind: "videos" },
    ];
    for (const item of standardFolders) {
      const full = joinPath(homeNorm, item.sub, env.isWin);
      try {
        const st = await app.files.stat(full);
        if (st && st.exists && st.isDir) {
          quickAccess.push({ label: item.label, path: full, iconKind: item.iconKind });
        }
      } catch (_) {}
    }
  }

  const drives = [];
  const seenDrives = new Set();
  for (const r of roots) {
    if (!r || !r.path) continue;
    const norm = normalizePath(r.path, env.isWin);
    if (!norm || samePath(norm, env.appData, env.isWin)) continue;
    const key = env.isWin ? norm.toLowerCase() : norm;
    if (seenDrives.has(key)) continue;
    seenDrives.add(key);

    if (env.isWin && /^[A-Za-z]:\\$/.test(norm)) {
      const letter = norm.slice(0, 2);
      drives.push({ label: `Local Disk (${letter})`, shortLabel: letter, path: norm });
    } else if (norm === "/") {
      drives.push({ label: "Root (/)", shortLabel: "/", path: "/" });
    } else {
      drives.push({ label: basenamePath(norm, env.isWin) || norm, shortLabel: norm, path: norm });
    }
  }

  if (drives.length === 0 && env.appData) {
    const appDataNorm = normalizePath(env.appData, env.isWin);
    drives.push({ label: "App Sandbox", shortLabel: "Sandbox", path: appDataNorm });
    if (quickAccess.length === 0) {
      quickAccess.push({ label: "App Sandbox", path: appDataNorm, iconKind: "home" });
    }
  }

  const [favorites, recent] = await Promise.all([listFavorites(), listRecent()]);
  const effectiveHome = homeAccessible
    ? normalizePath(env.home, env.isWin)
    : (drives[0] ? drives[0].path : normalizePath(env.appData, env.isWin));

  return {
    homeDir: effectiveHome,
    separator: env.sep,
    isWindows: env.isWin,
    quickAccess,
    drives,
    favorites,
    recent,
  };
});

app.rpc("listDir", async (payload) => {
  const opts = payload && typeof payload === "object" ? payload : {};
  const env = getStaticEnv();
  const targetPath = resolveInputPath(opts.path, env);
  const showHidden = Boolean(opts.showHidden);
  const sortBy = String(opts.sortBy || "name");
  const sortDir = String(opts.sortDir || "asc").toLowerCase() === "desc" ? "desc" : "asc";

  const st = await app.files.stat(targetPath);
  if (!st || !st.exists) {
    throw new Error(`Folder not found: ${targetPath}`);
  }
  if (!st.isDir) {
    throw new Error(`Path is not a directory: ${targetPath}`);
  }

  const rawEntries = await app.files.listDir(targetPath, { recursive: false, limit: 1500 });
  let hiddenCount = 0;
  let folders = 0;
  let files = 0;
  let totalBytes = 0;
  const entries = [];

  for (const raw of rawEntries) {
    if (!raw || !raw.name) continue;
    const isHidden = raw.name.startsWith(".");
    if (isHidden && !showHidden) {
      hiddenCount++;
      continue;
    }
    const isDir = Boolean(raw.isDir);
    const size = isDir ? 0 : Number(raw.size || 0);
    const modifiedAt = Number(raw.mtimeMs || 0);
    const { ext, kind } = classifyFile(raw.name, isDir);
    if (isDir) folders++;
    else {
      files++;
      totalBytes += size;
    }
    entries.push({
      name: raw.name,
      path: normalizePath(raw.path, env.isWin),
      isDir,
      size,
      modifiedAt,
      ext,
      kind,
    });
  }

  const dirMul = sortDir === "desc" ? -1 : 1;
  entries.sort((a, b) => {
    if (a.isDir !== b.isDir) return a.isDir ? -1 : 1;
    let cmp;
    switch (sortBy) {
      case "modifiedAt":
        cmp = a.modifiedAt - b.modifiedAt;
        break;
      case "size":
        cmp = a.size - b.size;
        break;
      case "kind":
        cmp = naturalCompare(a.kind, b.kind);
        break;
      default:
        cmp = naturalCompare(a.name, b.name);
        break;
    }
    if (cmp === 0) cmp = naturalCompare(a.name, b.name);
    return cmp * dirMul;
  });

  await recordRecentVisit(targetPath, env);
  const favDoc = await favoritesCol.get(pathDocId(targetPath, env.isWin));

  return {
    path: targetPath,
    name: basenamePath(targetPath, env.isWin) || targetPath,
    parentPath: dirnamePath(targetPath, env.isWin),
    breadcrumbs: buildBreadcrumbs(targetPath, env.isWin),
    entries,
    stats: {
      total: entries.length,
      folders,
      files,
      totalBytes,
      hiddenCount,
    },
    isPinned: Boolean(favDoc),
    truncated: rawEntries.length >= 1500,
  };
});

app.rpc("searchTree", async (payload, ctx) => {
  const opts = payload && typeof payload === "object" ? payload : {};
  const env = getStaticEnv();
  const targetRoot = resolveInputPath(opts.root, env);
  const query = String(opts.query || "").trim();
  const showHidden = Boolean(opts.showHidden);
  const maxResults = Math.min(Math.max(Number(opts.maxResults) || 150, 1), 500);

  if (!query) {
    return { root: targetRoot, query: "", matches: [], scanned: 0, truncated: false };
  }

  const st = await app.files.stat(targetRoot);
  if (!st || !st.exists || !st.isDir) {
    throw new Error(`Search root is not an accessible folder: ${targetRoot}`);
  }

  const qLower = query.toLowerCase();
  const excludeDirs = Array.from(NOISY_SEARCH_DIRS).filter((d) => !qLower.includes(d.toLowerCase()));
  const raw = await app.files.listDir(targetRoot, {
    recursive: true,
    limit: 3000,
    excludeDirs,
    skipHidden: !showHidden,
    callId: ctx && ctx.callId ? String(ctx.callId) : "",
  });
  const matches = [];

  for (const item of raw) {
    if (!item || !item.name) continue;
    const relPosix = String(item.name).replace(/\\/g, "/");
    const segs = relPosix.split("/").filter(Boolean);
    if (segs.length === 0) continue;

    let skip = false;
    for (let i = 0; i < segs.length; i++) {
      const seg = segs[i];
      if (NOISY_SEARCH_DIRS.has(seg) && !qLower.includes(seg.toLowerCase())) {
        skip = true;
        break;
      }
      if (!showHidden && seg.startsWith(".")) {
        skip = true;
        break;
      }
    }
    if (skip) continue;

    const baseName = segs[segs.length - 1];
    const baseLower = baseName.toLowerCase();
    const relLower = relPosix.toLowerCase();
    if (!baseLower.includes(qLower) && !relLower.includes(qLower)) continue;

    const isDir = Boolean(item.isDir);
    const { ext, kind } = classifyFile(baseName, isDir);
    const fullPath = normalizePath(item.path, env.isWin);
    const score = baseLower === qLower ? 0 : baseLower.startsWith(qLower) ? 1 : baseLower.includes(qLower) ? 2 : 3;

    matches.push({
      score,
      name: baseName,
      relativePath: relPosix,
      path: fullPath,
      parentPath: dirnamePath(fullPath, env.isWin),
      isDir,
      size: isDir ? 0 : Number(item.size || 0),
      modifiedAt: Number(item.mtimeMs || 0),
      ext,
      kind,
    });
  }

  matches.sort((a, b) => {
    if (a.score !== b.score) return a.score - b.score;
    if (a.isDir !== b.isDir) return a.isDir ? -1 : 1;
    return naturalCompare(a.relativePath, b.relativePath);
  });

  const sliced = matches.slice(0, maxResults).map(({ score: _score, ...rest }) => rest);
  return {
    root: targetRoot,
    query,
    matches: sliced,
    scanned: raw.length,
    truncated: raw.length >= 3000 || matches.length > maxResults,
  };
});

app.rpc("readPreview", async (payload) => {
  const opts = payload && typeof payload === "object" ? payload : {};
  const env = getStaticEnv();
  const targetPath = normalizePath(opts.path, env.isWin);
  if (!targetPath) throw new Error("File path is required");

  const st = await app.files.stat(targetPath);
  if (!st || !st.exists) {
    throw new Error(`File not found: ${targetPath}`);
  }

  const name = basenamePath(targetPath, env.isWin) || targetPath;
  const modifiedAt = Number(st.mtimeMs || 0);
  const size = Number(st.size || 0);

  if (st.isDir) {
    return {
      kind: "directory",
      name,
      path: targetPath,
      size: 0,
      modifiedAt,
      ext: "",
      fileKind: "Folder",
      editable: false,
    };
  }

  if (st.isFile === false) {
    return {
      kind: "binary",
      name,
      path: targetPath,
      size,
      modifiedAt,
      ext: "",
      fileKind: "Special",
      editable: false,
      message: "Preview unavailable for special files",
    };
  }

  const { ext, kind: fileKind } = classifyFile(name, false);

  if (IMAGE_MIME[ext]) {
    if (size > MAX_IMAGE_PREVIEW_BYTES) {
      return {
        kind: "binary",
        name,
        path: targetPath,
        size,
        modifiedAt,
        ext,
        fileKind,
        editable: false,
        message: "Image exceeds 4 MB preview limit",
      };
    }
    const b64 = await app.files.readBase64(targetPath);
    const mime = IMAGE_MIME[ext];
    return {
      kind: "image",
      mime,
      dataUrl: `data:${mime};base64,${b64}`,
      name,
      path: targetPath,
      size,
      modifiedAt,
      ext,
      fileKind,
      editable: false,
    };
  }

  if (isTextPreviewable(name, ext, fileKind)) {
    if (size > MAX_TEXT_PREVIEW_BYTES) {
      return {
        kind: "binary",
        name,
        path: targetPath,
        size,
        modifiedAt,
        ext,
        fileKind,
        editable: false,
        message: "File exceeds 256 KB inline text preview limit",
      };
    }
    const content = await app.files.readText(targetPath);
    if (content.includes("\u0000")) {
      return {
        kind: "binary",
        name,
        path: targetPath,
        size,
        modifiedAt,
        ext,
        fileKind,
        editable: false,
        message: "Binary content detected — text preview unavailable",
      };
    }
    const lineCount = content.length === 0 ? 0 : content.split(/\r?\n/).length;
    return {
      kind: "text",
      content,
      lineCount,
      name,
      path: targetPath,
      size,
      modifiedAt,
      ext,
      fileKind,
      editable: true,
    };
  }

  return {
    kind: "binary",
    name,
    path: targetPath,
    size,
    modifiedAt,
    ext,
    fileKind,
    editable: false,
    message: "Preview unavailable for this file type",
  };
});

app.rpc("saveFile", async (payload) => {
  const opts = payload && typeof payload === "object" ? payload : {};
  const env = getStaticEnv();
  const targetPath = normalizePath(opts.path, env.isWin);
  if (!targetPath) throw new Error("File path is required");

  const existing = await app.files.stat(targetPath);
  if (existing && existing.exists && existing.isDir) {
    throw new Error("Cannot save text content to a directory");
  }

  const content = String(opts.content ?? "");
  await app.files.writeText(targetPath, content);
  const fresh = await app.files.stat(targetPath);
  app.events.emit("fs_changed", {
    op: "save",
    path: targetPath,
    parent: dirnamePath(targetPath, env.isWin),
  });
  return {
    ok: true,
    path: targetPath,
    size: Number((fresh && fresh.size) || 0),
    modifiedAt: Number((fresh && fresh.mtimeMs) || Date.now()),
    stat: fresh,
  };
});

app.rpc("createFolder", async (payload) => {
  const opts = payload && typeof payload === "object" ? payload : {};
  const env = getStaticEnv();
  const parent = resolveInputPath(opts.parent, env);
  const cleanName = validateSingleName(opts.name, env.isWin);

  const st = await app.files.stat(parent);
  if (!st || !st.exists || !st.isDir) {
    throw new Error(`Parent folder does not exist: ${parent}`);
  }
  const joined = joinPath(parent, cleanName, env.isWin);
  if (await app.files.exists(joined)) {
    throw new Error(`An item named "${cleanName}" already exists here`);
  }
  await app.files.mkdir(joined);
  app.events.emit("fs_changed", { op: "mkdir", path: joined, parent });
  return { ok: true, path: joined, name: cleanName };
});

app.rpc("createFile", async (payload) => {
  const opts = payload && typeof payload === "object" ? payload : {};
  const env = getStaticEnv();
  const parent = resolveInputPath(opts.parent, env);
  const cleanName = validateSingleName(opts.name, env.isWin);

  const st = await app.files.stat(parent);
  if (!st || !st.exists || !st.isDir) {
    throw new Error(`Parent folder does not exist: ${parent}`);
  }
  const joined = joinPath(parent, cleanName, env.isWin);
  if (await app.files.exists(joined)) {
    throw new Error(`An item named "${cleanName}" already exists here`);
  }
  await app.files.writeText(joined, String(opts.content ?? ""));
  app.events.emit("fs_changed", { op: "create", path: joined, parent });
  return { ok: true, path: joined, name: cleanName };
});

app.rpc("renameItem", async (payload) => {
  const opts = payload && typeof payload === "object" ? payload : {};
  const env = getStaticEnv();
  const from = normalizePath(opts.from, env.isWin);
  if (!from) throw new Error("Source path is required");
  if (isProtectedRoot(from, env)) {
    throw new Error("Cannot rename a protected root directory");
  }
  const cleanName = validateSingleName(opts.newName, env.isWin);

  const st = await app.files.stat(from);
  if (!st || !st.exists) {
    throw new Error(`Item not found: ${from}`);
  }
  if (st.path && isProtectedRoot(st.path, env)) {
    throw new Error("Cannot rename a protected root directory");
  }
  const parent = dirnamePath(from, env.isWin);
  if (!parent) throw new Error("Cannot determine parent folder");
  const to = joinPath(parent, cleanName, env.isWin);
  if (from === to) {
    return { ok: true, from, to, name: cleanName };
  }
  const caseOnlyChange = samePath(from, to, env.isWin);
  if (!caseOnlyChange && (await app.files.exists(to))) {
    throw new Error(`An item named "${cleanName}" already exists here`);
  }
  await app.files.move(from, to);

  // Update favorite reference if a pinned folder was renamed.
  const oldFavId = pathDocId(from, env.isWin);
  const oldFav = await favoritesCol.get(oldFavId);
  if (oldFav) {
    await favoritesCol.remove(oldFavId);
    await favoritesCol.put(pathDocId(to, env.isWin), {
      path: to,
      label: cleanName,
      pinnedAt: Number(oldFav.pinnedAt || Date.now()),
    });
  }

  app.events.emit("fs_changed", { op: "rename", from, to, parent });
  return { ok: true, from, to, name: cleanName };
});

app.rpc("copyItems", async (payload) => {
  const opts = payload && typeof payload === "object" ? payload : {};
  const env = getStaticEnv();
  const paths = Array.isArray(opts.paths) ? opts.paths.map((p) => normalizePath(p, env.isWin)).filter(Boolean) : [];
  if (paths.length === 0) throw new Error("No items selected to copy");

  const targetDir = resolveInputPath(opts.targetDir, env);
  const targetSt = await app.files.stat(targetDir);
  if (!targetSt || !targetSt.exists || !targetSt.isDir) {
    throw new Error(`Target folder does not exist: ${targetDir}`);
  }
  const canonTargetDir = normalizePath(targetSt.path || targetDir, env.isWin);

  const copied = [];
  for (const src of paths) {
    const srcSt = await app.files.stat(src);
    if (!srcSt || !srcSt.exists) {
      throw new Error(`Source not found: ${src}`);
    }
    const canonSrc = normalizePath(srcSt.path || src, env.isWin);
    if (
      srcSt.isDir &&
      (isSameOrSubPath(src, targetDir, env.isWin) ||
        isSameOrSubPath(canonSrc, targetDir, env.isWin) ||
        isSameOrSubPath(src, canonTargetDir, env.isWin) ||
        isSameOrSubPath(canonSrc, canonTargetDir, env.isWin))
    ) {
      throw new Error(`Cannot copy folder "${basenamePath(src, env.isWin)}" into itself`);
    }
    const baseName = basenamePath(src, env.isWin);
    const dest = await resolveCollisionFreeDest(targetDir, baseName, Boolean(srcSt.isDir), env.isWin);
    await copyRecursive(src, dest.path, env.isWin, 0, new Set());
    copied.push({ from: src, to: dest.path, name: dest.name });
  }

  app.events.emit("fs_changed", { op: "copy", targetDir, count: copied.length });
  return { ok: true, copied, count: copied.length };
});

app.rpc("moveItems", async (payload) => {
  const opts = payload && typeof payload === "object" ? payload : {};
  const env = getStaticEnv();
  const paths = Array.isArray(opts.paths) ? opts.paths.map((p) => normalizePath(p, env.isWin)).filter(Boolean) : [];
  if (paths.length === 0) throw new Error("No items selected to move");

  const targetDir = resolveInputPath(opts.targetDir, env);
  const targetSt = await app.files.stat(targetDir);
  if (!targetSt || !targetSt.exists || !targetSt.isDir) {
    throw new Error(`Target folder does not exist: ${targetDir}`);
  }
  const canonTargetDir = normalizePath(targetSt.path || targetDir, env.isWin);

  const moved = [];
  for (const src of paths) {
    if (isProtectedRoot(src, env)) {
      throw new Error(`Cannot move protected directory: ${src}`);
    }
    const srcSt = await app.files.stat(src);
    if (!srcSt || !srcSt.exists) {
      throw new Error(`Source not found: ${src}`);
    }
    const canonSrc = normalizePath(srcSt.path || src, env.isWin);
    if (isProtectedRoot(canonSrc, env)) {
      throw new Error(`Cannot move protected directory: ${src}`);
    }
    if (
      srcSt.isDir &&
      (isSameOrSubPath(src, targetDir, env.isWin) ||
        isSameOrSubPath(canonSrc, targetDir, env.isWin) ||
        isSameOrSubPath(src, canonTargetDir, env.isWin) ||
        isSameOrSubPath(canonSrc, canonTargetDir, env.isWin))
    ) {
      throw new Error(`Cannot move folder "${basenamePath(src, env.isWin)}" into itself`);
    }
    const baseName = basenamePath(src, env.isWin);
    const dst = joinPath(targetDir, baseName, env.isWin);
    if (samePath(src, dst, env.isWin)) {
      continue;
    }
    if (await app.files.exists(dst)) {
      throw new Error(`An item named "${baseName}" already exists in the destination`);
    }
    try {
      await app.files.move(src, dst);
    } catch (moveErr) {
      if (!isExdevError(moveErr)) {
        throw moveErr;
      }
      // Cross-device move fallback (EXDEV only): verify complete recursive copy before removing source.
      const copyRes = await copyRecursive(src, dst, env.isWin, 0, new Set(), { requireComplete: true });
      if (copyRes && copyRes.truncated) {
        throw new Error(
          `Refusing to remove "${baseName}" after cross-device copy because directory listing was truncated`,
          { cause: moveErr },
        );
      }
      await app.files.remove(src, { recursive: true });
    }
    moved.push({ from: src, to: dst, name: baseName });
  }

  app.events.emit("fs_changed", { op: "move", targetDir, count: moved.length });
  return { ok: true, moved, count: moved.length };
});

app.rpc("deleteItems", async (payload) => {
  const opts = payload && typeof payload === "object" ? payload : {};
  const env = getStaticEnv();
  const paths = Array.isArray(opts.paths) ? opts.paths.map((p) => normalizePath(p, env.isWin)).filter(Boolean) : [];
  if (paths.length === 0) throw new Error("No items selected to delete");

  const deleted = [];
  for (const p of paths) {
    if (isProtectedRoot(p, env)) {
      throw new Error(`Refusing to delete protected root directory: ${p}`);
    }
    try {
      const st = await app.files.stat(p);
      if (st && st.exists && st.path && isProtectedRoot(st.path, env)) {
        throw new Error(`Refusing to delete protected root directory: ${p}`);
      }
    } catch (err) {
      if (err && err.message && String(err.message).includes("protected root")) {
        throw err;
      }
      // Allow removing dangling symlinks even if stat fails or target does not exist.
    }
    await app.files.remove(p, { recursive: true });
    deleted.push(p);
    const id = pathDocId(p, env.isWin);
    await favoritesCol.remove(id);
    await recentCol.remove(id);
  }

  app.events.emit("fs_changed", { op: "delete", paths: deleted, count: deleted.length });
  return { ok: true, deleted, count: deleted.length };
});

app.rpc("togglePin", async (payload) => {
  const opts = payload && typeof payload === "object" ? payload : {};
  const env = getStaticEnv();
  const targetPath = resolveInputPath(opts.path, env);
  if (!targetPath) throw new Error("Folder path is required");

  const id = pathDocId(targetPath, env.isWin);
  const existing = await favoritesCol.get(id);
  let pinned;
  if (existing) {
    await favoritesCol.remove(id);
    pinned = false;
  } else {
    const label = String(opts.label || "").trim() || basenamePath(targetPath, env.isWin) || targetPath;
    await favoritesCol.put(id, {
      path: targetPath,
      label,
      pinnedAt: Date.now(),
    });
    pinned = true;
  }
  const favorites = await listFavorites();
  app.events.emit("fs_changed", { op: "pin", path: targetPath, pinned });
  return { pinned, path: targetPath, favorites };
});

app.rpc("aiAnalyzeFolder", async (payload) => {
  const opts = payload && typeof payload === "object" ? payload : {};
  const env = getStaticEnv();
  const targetPath = resolveInputPath(opts.path, env);

  const st = await app.files.stat(targetPath);
  if (!st || !st.exists || !st.isDir) {
    throw new Error(`Folder not found: ${targetPath}`);
  }

  const raw = await app.files.listDir(targetPath, { recursive: false, limit: 500 });
  const enriched = raw
    .filter((e) => e && e.name)
    .map((e) => {
      const isDir = Boolean(e.isDir);
      const { kind } = classifyFile(e.name, isDir);
      return {
        name: e.name,
        isDir,
        kind,
        size: isDir ? 0 : Number(e.size || 0),
      };
    });

  enriched.sort((a, b) => {
    if (a.isDir !== b.isDir) return a.isDir ? -1 : 1;
    if (b.size !== a.size) return b.size - a.size;
    return naturalCompare(a.name, b.name);
  });

  const sample = enriched.slice(0, 60);
  const folderCount = enriched.filter((e) => e.isDir).length;
  const fileCount = enriched.length - folderCount;
  const totalBytes = enriched.reduce((sum, e) => sum + e.size, 0);

  const lines = sample.map((item) =>
    item.isDir ? `- [Folder] ${item.name}` : `- [${item.kind}] ${item.name} (${formatBytesText(item.size)})`
  );

  const prompt = [
    `Folder: ${targetPath}`,
    `Totals: ${enriched.length} items (${folderCount} folders, ${fileCount} files, ${formatBytesText(totalBytes)})`,
    sample.length > 0 ? `Top ${sample.length} entries:\n${lines.join("\n")}` : "This folder is empty.",
    "",
    "Provide exactly 4 concise bullet points (each starting with '- '):",
    "1. What this folder appears to contain.",
    "2. Notable large files, file types, or structural patterns.",
    "3. Two practical cleanup or organization suggestions.",
    "4. One quick next action the user might want to take.",
  ].join("\n");

  let summary;
  try {
    const rawSummary = await app.ai.complete({
      system: "You are a concise, practical file explorer assistant. Respond with 4 short plain-text bullet points starting with '- '. No preamble, no markdown headings.",
      prompt,
      maxTokens: 420,
      temperature: 0.3,
    });
    summary = String(rawSummary || "").trim();
  } catch (err) {
    const code = err && typeof err.code === "string" ? err.code : "";
    const msg = err && err.message ? String(err.message) : String(err || "");
    if (code === "EACCES" || /EACCES|not granted/i.test(msg)) {
      throw new Error("AI capability is disabled for Files. Enable AI access in app settings.", { cause: err });
    }
    if (code === "ECONFIG" || /not configured/i.test(msg)) {
      throw new Error("AI is not configured on this daemon. Configure a gateway and model in settings.", { cause: err });
    }
    if (code === "HTTP_401" || code === "HTTP_403" || /unauthorized|forbidden|invalid api key/i.test(msg)) {
      throw new Error("AI analysis failed due to authentication or permissions.", { cause: err });
    }
    throw new Error(msg || "AI analysis is unavailable right now.", { cause: err });
  }

  if (!summary) {
    throw new Error("AI returned an empty folder analysis. Try again or verify your model configuration.");
  }

  return {
    path: targetPath,
    summary,
    itemCount: enriched.length,
    analyzedCount: sample.length,
  };
});

export default app;
