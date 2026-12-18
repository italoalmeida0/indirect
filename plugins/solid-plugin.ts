import type { BunPlugin } from "bun";
import { existsSync, mkdirSync, readFileSync, renameSync, unlinkSync, writeFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import path from "node:path";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";

const ROOT = path.resolve(import.meta.dir, "..");
const CACHE_DIR = path.join(ROOT, ".cache", "solid-babel");
const CACHE_SCHEMA = "solid-babel-v1";

function pkgVersion(pkgName: string): string {
  try {
    const pkgPath = path.join(ROOT, "node_modules", pkgName, "package.json");
    return JSON.parse(readFileSync(pkgPath, "utf8")).version ?? "unknown";
  } catch {
    return "unknown";
  }
}

const CONFIG_KEY = [
  CACHE_SCHEMA,
  `babel=${pkgVersion("@babel/core")}`,
  `ts=${pkgVersion("@babel/preset-typescript")}`,
  `solid=${pkgVersion("babel-preset-solid")}`,
  "generate=dom",
  "isTSX=true",
  "allExtensions=true",
].join("|");

let cacheDirReady = false;
function ensureCacheDir(): void {
  if (cacheDirReady) return;
  mkdirSync(CACHE_DIR, { recursive: true });
  cacheDirReady = true;
}

function cacheHash(filePath: string, code: string, isTs: boolean): string {
  const rel = path.relative(ROOT, filePath).replaceAll("\\", "/");
  const hasher = new Bun.CryptoHasher("sha256");
  hasher.update(CONFIG_KEY);
  hasher.update("\0");
  hasher.update(process.env.NODE_ENV ?? "");
  hasher.update("\0");
  hasher.update(isTs ? "ts" : "js");
  hasher.update("\0");
  hasher.update(rel);
  hasher.update("\0");
  hasher.update(code);
  return hasher.digest("hex");
}

function writeCacheAtomic(cachePath: string, contents: string): void {
  ensureCacheDir();
  const tmpPath = `${cachePath}.${process.pid}.${Math.random().toString(36).slice(2)}.tmp`;
  try {
    writeFileSync(tmpPath, contents, "utf8");
    renameSync(tmpPath, cachePath);
  } catch {
    // Another concurrent build/Playwright worker may have populated the same
    // content-addressed entry; clean up our temp file and ignore.
    try {
      unlinkSync(tmpPath);
    } catch {}
  }
}

/**
 * SolidJS JSX transform for .jsx/.tsx sources with content-addressed disk cache.
 * (bun-plugin-solid@1.0.0 parses TSX without `isTSX: true` and breaks on it,
 * so we call Babel with the correct preset options ourselves.)
 */
export default {
  name: "solid-tsx-transform",

  setup(build) {
    const useCache = process.env.INDIRECT_NO_BABEL_CACHE !== "1";

    build.onLoad({ filter: /\.(js|ts)x$/ }, async (args) => {
      const code = await readFile(args.path, "utf8");
      const isTs = args.path.endsWith(".tsx") || args.path.endsWith(".ts");

      if (useCache) {
        const key = cacheHash(args.path, code, isTs);
        const cachePath = path.join(CACHE_DIR, `${key}.cache`);
        if (existsSync(cachePath)) {
          try {
            const cached = await readFile(cachePath, "utf8");
            return { contents: cached, loader: "js" };
          } catch {
            // Fall through to fresh transform if cache read fails.
          }
        }

        const out = await transformAsync(code, {
          filename: args.path,
          // Babel runs presets last-to-first: preset-typescript (with isTSX)
          // strips types while preserving JSX, then babel-preset-solid compiles
          // the JSX. Requires @babel/core + preset-typescript v7 (v8 removed
          // the isTSX/allExtensions options).
          presets: [
            [solidPreset, { generate: "dom" }] as const,
            ...(isTs ? [[tsPreset, { isTSX: true, allExtensions: true }] as const] : []),
          ],
          sourceMaps: false,
          babelrc: false,
          configFile: false,
        });
        const transformed = out?.code ?? code;
        writeCacheAtomic(cachePath, transformed);
        return { contents: transformed, loader: "js" };
      }

      const out = await transformAsync(code, {
        filename: args.path,
        presets: [
          [solidPreset, { generate: "dom" }] as const,
          ...(isTs ? [[tsPreset, { isTSX: true, allExtensions: true }] as const] : []),
        ],
        sourceMaps: false,
        babelrc: false,
        configFile: false,
      });
      return { contents: out?.code ?? code, loader: "js" };
    });
  },
} as BunPlugin;
