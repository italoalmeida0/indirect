import {
  existsSync,
  mkdirSync,
  readdirSync,
  readFileSync,
  renameSync,
  statSync,
  unlinkSync,
  writeFileSync,
} from "node:fs";
import { dirname, join, relative, resolve } from "node:path";
import type { BunPlugin } from "bun";

const VIRTUAL_MODULE_ID = "virtual:icons";
const REGISTRY_FILE = ".cache/iconify/registry.js";
const MANIFEST_VERSION = 1;

interface IconData {
  body: string;
  height: number;
  width: number;
}

interface IconifyIcon {
  body: string;
  height?: number;
  hidden?: boolean;
  width?: number;
}

interface IconifyAlias {
  parent: string;
}

interface IconifyJSON {
  aliases?: Record<string, IconifyAlias>;
  height?: number;
  icons: Record<string, IconifyIcon>;
  info?: {
    height?: number;
    palette?: boolean;
    width?: number;
  };
  prefix: string;
  width?: number;
}

interface IconifyManifest {
  version: number;
  pkgSignature: string;
  /** relPath -> [mtimeMs, size, candidateNames[]] */
  files: Record<string, { mtimeMs: number; size: number; names: string[] }>;
  /** Resolved icon metadata cache (avoids re-parsing 3.67 MiB JSON on warm runs). */
  icons: Record<string, IconData>;
}

const collectionCache = new Map<string, IconifyJSON>();
const collectedIcons = new Map<string, IconData>();
const failedCollections = new Set<string>();

function loadCollection(collection: string): IconifyJSON | null {
  if (collectionCache.has(collection)) return collectionCache.get(collection)!;
  if (failedCollections.has(collection)) return null;

  const paths = [
    `@iconify-json/${collection}/icons.json`,
    `@iconify/json/json/${collection}.json`,
  ];

  for (const p of paths) {
    try {
      const resolvedPath = require.resolve(p);
      const data = JSON.parse(readFileSync(resolvedPath, "utf-8")) as IconifyJSON;
      collectionCache.set(collection, data);
      return data;
    } catch {}
  }

  failedCollections.add(collection);
  return null;
}

function resolveIcon(
  data: IconifyJSON,
  iconName: string,
  visited = new Set<string>(),
): IconifyIcon | null {
  if (visited.has(iconName)) return null;
  visited.add(iconName);

  const direct = data.icons[iconName];
  if (direct) {
    return direct.hidden ? null : direct;
  }

  const alias = data.aliases?.[iconName];
  if (alias?.parent) {
    return resolveIcon(data, alias.parent, visited);
  }

  return null;
}

function getIconData(name: string): IconData | null {
  const parts = name.split(":");
  if (parts.length !== 2) return null;
  const [collection, iconName] = parts;

  const data = loadCollection(collection);
  if (!data) return null;

  const icon = resolveIcon(data, iconName);
  if (!icon) return null;

  return {
    body: icon.body,
    height: icon.height ?? data.height ?? data.info?.height ?? 24,
    width: icon.width ?? data.width ?? data.info?.width ?? 24,
  };
}

const ALL_ICONS_REGEX = /["']([a-z][a-z0-9-]*:[a-z0-9][a-z0-9-]*)["']/gi;

function extractCandidateNames(code: string): string[] {
  if (!code.includes(":")) return [];
  const names = new Set<string>();
  for (const match of code.matchAll(ALL_ICONS_REGEX)) {
    const name = match[1] || "";
    if (name) names.add(name);
  }
  return [...names];
}

function iconifyPackageSignature(cwd: string): string {
  const parts: string[] = [];
  const scopeDir = join(cwd, "node_modules", "@iconify-json");
  if (existsSync(scopeDir)) {
    for (const pkg of readdirSync(scopeDir).sort()) {
      const pkgJson = join(scopeDir, pkg, "package.json");
      const iconsJson = join(scopeDir, pkg, "icons.json");
      try {
        const ver = JSON.parse(readFileSync(pkgJson, "utf-8")).version ?? "";
        const st = statSync(iconsJson);
        parts.push(`${pkg}@${ver}:${st.size}:${Math.trunc(st.mtimeMs)}`);
      } catch {}
    }
  }
  const monolithPkg = join(cwd, "node_modules", "@iconify", "json", "package.json");
  if (existsSync(monolithPkg)) {
    try {
      const ver = JSON.parse(readFileSync(monolithPkg, "utf-8")).version ?? "";
      parts.push(`@iconify/json@${ver}`);
    } catch {}
  }
  return parts.join("|");
}

function walkSourceStats(
  dir: string,
  cwd: string,
  out: Map<string, { fullPath: string; mtimeMs: number; size: number }>,
): void {
  if (!existsSync(dir)) return;
  const entries = readdirSync(dir);
  for (const entry of entries) {
    const fullPath = join(dir, entry);
    const stat = statSync(fullPath);
    if (stat.isDirectory()) {
      if (/^(node_modules|dist|\.git|\.cache)$/.test(entry)) continue;
      walkSourceStats(fullPath, cwd, out);
    } else if (/\.[jt]sx?$/.test(entry)) {
      const rel = relative(cwd, fullPath).replaceAll("\\", "/");
      out.set(rel, { fullPath, mtimeMs: Math.trunc(stat.mtimeMs), size: stat.size });
    }
  }
}

function writeFileAtomic(filePath: string, content: string): void {
  mkdirSync(dirname(filePath), { recursive: true });
  const tmpPath = `${filePath}.${process.pid}.${Math.random().toString(36).slice(2)}.tmp`;
  try {
    writeFileSync(tmpPath, content, "utf-8");
    renameSync(tmpPath, filePath);
  } catch {
    try {
      unlinkSync(tmpPath);
    } catch {}
    // Fallback if another concurrent worker raced on Windows rename.
    try {
      if (readFileSync(filePath, "utf-8") === content) return;
      writeFileSync(filePath, content, "utf-8");
    } catch {}
  }
}

function manifestPathFor(cwd: string, dirs: string[]): string {
  const dirsKey = dirs.map((d) => relative(cwd, d).replaceAll("\\", "/")).sort().join("|");
  const isDefault = dirsKey === "web/src";
  if (isDefault) return join(cwd, ".cache/iconify/manifest.json");
  const hash = new Bun.CryptoHasher("sha256").update(dirsKey).digest("hex").slice(0, 12);
  return join(cwd, `.cache/iconify/manifest-${hash}.json`);
}

function generateRegistryModule(): string {
  const entries = Array.from(collectedIcons.entries())
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([name, data]) => `  "${name}": ${JSON.stringify(data)}`)
    .join(",\n");

  return `export const registry = {
${entries}
};
export default registry;
`;
}

function writeRegistryFile(cwd: string): void {
  const filePath = join(cwd, REGISTRY_FILE);
  const content = generateRegistryModule();

  mkdirSync(dirname(filePath), { recursive: true });
  try {
    const existing = readFileSync(filePath, "utf-8");
    if (existing === content) return;
  } catch {}

  writeFileAtomic(filePath, content);
  console.log(`[iconify-solid] Inlined ${collectedIcons.size} icons into registry`);
}

function syncIcons(cwd: string, dirs: string[]): void {
  const registryPath = join(cwd, REGISTRY_FILE);
  const manifestPath = manifestPathFor(cwd, dirs);
  const pkgSignature = iconifyPackageSignature(cwd);

  const currentFiles = new Map<string, { fullPath: string; mtimeMs: number; size: number }>();
  for (const dir of dirs) {
    walkSourceStats(dir, cwd, currentFiles);
  }

  let prevManifest: IconifyManifest | null = null;
  if (process.env.INDIRECT_NO_ICONIFY_CACHE !== "1" && existsSync(manifestPath)) {
    try {
      const parsed = JSON.parse(readFileSync(manifestPath, "utf-8")) as IconifyManifest;
      if (parsed && parsed.version === MANIFEST_VERSION && parsed.pkgSignature === pkgSignature) {
        prevManifest = parsed;
      }
    } catch {}
  }

  // Fast path: every scanned file has identical mtime & size AND registry.js exists.
  // Skips reading all 264+ source files AND skips JSON.parse of 3.67 MiB icon packs!
  if (prevManifest && existsSync(registryPath)) {
    const prevEntries = prevManifest.files;
    let allMatch = Object.keys(prevEntries).length === currentFiles.size;
    if (allMatch) {
      for (const [rel, meta] of currentFiles) {
        const prev = prevEntries[rel];
        if (!prev || prev.mtimeMs !== meta.mtimeMs || prev.size !== meta.size) {
          allMatch = false;
          break;
        }
      }
    }
    if (allMatch) {
      return;
    }
  }

  // Incremental path (or cold scan): only read modified/new files, and reuse
  // cached IconData for unchanged icon names so untouched icon packs stay unparsed.
  collectedIcons.clear();
  collectionCache.clear();
  failedCollections.clear();

  const cachedIconMap = prevManifest?.icons ?? {};
  const nextFiles: IconifyManifest["files"] = {};
  const allCandidates = new Set<string>();

  for (const [rel, meta] of currentFiles) {
    const prev = prevManifest?.files[rel];
    let names: string[];
    if (prev && prev.mtimeMs === meta.mtimeMs && prev.size === meta.size) {
      names = prev.names;
    } else {
      try {
        const content = readFileSync(meta.fullPath, "utf-8");
        names = extractCandidateNames(content);
      } catch {
        names = [];
      }
    }
    nextFiles[rel] = { mtimeMs: meta.mtimeMs, size: meta.size, names };
    for (const n of names) allCandidates.add(n);
  }

  const nextIcons: Record<string, IconData> = {};
  for (const name of allCandidates) {
    const cached = cachedIconMap[name];
    if (cached) {
      collectedIcons.set(name, cached);
      nextIcons[name] = cached;
      continue;
    }
    const resolved = getIconData(name);
    if (resolved) {
      collectedIcons.set(name, resolved);
      nextIcons[name] = resolved;
    }
  }

  writeRegistryFile(cwd);
  const nextManifest: IconifyManifest = {
    version: MANIFEST_VERSION,
    pkgSignature,
    files: nextFiles,
    icons: nextIcons,
  };
  writeFileAtomic(manifestPath, JSON.stringify(nextManifest));
}

/**
 * SolidJS-compatible Iconify Bun Plugin.
 * Scans directories, extracts icons from @iconify-json/* packages at build-time,
 * and resolves `virtual:icons` WITHOUT hijacking JSX/TSX loaders.
 * This guarantees Babel 7 + babel-preset-solid runs cleanly on all SolidJS components!
 */
export function iconifySolidPlugin(options: { dirs?: string[] } = {}): BunPlugin {
  const cwd = process.cwd();
  const dirs = options.dirs && options.dirs.length > 0
    ? options.dirs.map((d) => resolve(cwd, d))
    : [resolve(cwd, "web/src")];

  syncIcons(cwd, dirs);

  return {
    name: "iconify-solid",
    setup(build) {
      build.onResolve({ filter: new RegExp(`^${VIRTUAL_MODULE_ID}$`) }, () => {
        return {
          path: resolve(cwd, REGISTRY_FILE),
        };
      });
    },
  };
}

export default iconifySolidPlugin();
