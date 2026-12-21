/**
 * Vendored generative-ui lib modules (d3, gsap, chart, three, leaflet,
 * cannon-es, matter-js, mnemonist, obliterator, pandemonium, graphology,
 * talisman): one shared reader for the served widget docs (gen-ui.ts) and the
 * lint page (widget-lint.ts), so both resolve the same single-file ESM bundles.
 */
import { createHash } from "node:crypto";
import { existsSync, readFileSync } from "node:fs";
import path from "node:path";
import { APP_ONLY_LIB_FILES, GEN_UI_LIB_FILES } from "../../scripts/vendor-gen-ui-libs";

export { APP_ONLY_LIB_FILES, GEN_UI_LIB_FILES };

const REPO_ROOT = path.resolve(import.meta.dir, "../..");
const DIST_VENDOR_DIR = path.join(REPO_ROOT, "dist/vendor/gen-ui");
const DEV_VENDOR_DIR = path.join(REPO_ROOT, "web/public/vendor/gen-ui");

/** Candidate roots for the vendored build output (gitignored artifacts). */
function vendorDirs(): string[] {
  const dirs: string[] = [];
  const staticDir = process.env.STATIC_DIR?.trim();
  if (staticDir) {
    dirs.push(path.resolve(staticDir, "vendor/gen-ui"));
  }
  const ordered =
    process.env.NODE_ENV === "production"
      ? [DIST_VENDOR_DIR, DEV_VENDOR_DIR]
      : [DEV_VENDOR_DIR, DIST_VENDOR_DIR];
  for (const dir of ordered) {
    if (!dirs.includes(dir)) dirs.push(dir);
  }
  return dirs;
}

export function readVendorFile(file: string): string | null {
  for (const dir of vendorDirs()) {
    const p = path.join(dir, file);
    if (!p.startsWith(dir + path.sep)) return null; // no traversal
    try {
      if (existsSync(p)) return readFileSync(p, "utf8");
    } catch {
      // keep looking
    }
  }
  return null;
}

const vendorVersionCache = new Map<string, string>();

/**
 * Cached 8-char SHA-256 hex digest of a vendored library file (for `?v=` cache
 * busting on immutable module URLs), falling back to `"1"` if absent.
 */
export function vendorFileVersion(file: string): string {
  const cacheKey = `${process.env.STATIC_DIR ?? ""}\0${process.env.NODE_ENV ?? ""}\0${file}`;
  const cached = vendorVersionCache.get(cacheKey);
  if (cached) return cached;
  const source = readVendorFile(file);
  if (source == null) return "1";
  const digest = createHash("sha256").update(source).digest("hex").slice(0, 8);
  vendorVersionCache.set(cacheKey, digest);
  return digest;
}

/** Shared library module files available to generative_ui widgets via /api/indirect-code/gen-ui/lib/. */
export const LIB_MODULE_FILES = new Set<string>(Object.values(GEN_UI_LIB_FILES));

/** App-only library module files served exclusively via /api/indirect-code/apps/lib/. */
export const APP_ONLY_MODULE_FILES = new Set<string>(Object.values(APP_ONLY_LIB_FILES));

/**
 * The vendored lib specifiers a compiled module actually references
 * (static imports and the appended global prelude), keyed by specifier —
 * the lint page maps exactly these to local copies of the bundles.
 *
 * Scans ONLY `GEN_UI_LIB_FILES` by default so Talk widget Obscura lint never
 * copies app-only bundles (e.g. `xterm.js`). Pass `{ includeAppOnly: true }`
 * for Personal App lint.
 */
export function referencedLibModules(
  code: string,
  opts?: { includeAppOnly?: boolean },
): Map<string, string> {
  const entries = opts?.includeAppOnly
    ? [...Object.entries(GEN_UI_LIB_FILES), ...Object.entries(APP_ONLY_LIB_FILES)]
    : Object.entries(GEN_UI_LIB_FILES);
  const out = new Map<string, string>();
  for (const [spec, file] of entries) {
    const quoted = `["']${spec.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}["']`;
    if (new RegExp(`(?:from\\s*|import\\s*(?:\\(\\s*)?)${quoted}`).test(code)) out.set(spec, file);
  }
  return out;
}
