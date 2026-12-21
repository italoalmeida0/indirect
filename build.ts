process.env.NODE_ENV = "production";

import {
  cpSync,
  existsSync,
  mkdirSync,
  readdirSync,
  readFileSync as readFileSyncImpl,
  rmSync,
  statSync,
  utimesSync,
  writeFileSync as writeFileSyncImpl,
} from "fs";
import path from "path";
import { fileURLToPath } from "url";

import tailwindPlugin from "./plugins/tailwind-plugin";
import solidPlugin from "./plugins/solid-plugin";
import iconifyPlugin from "./plugins/iconify-solid-plugin";
import { vendorGenUiLibs } from "./scripts/vendor-gen-ui-libs";

const ROOT = path.dirname(fileURLToPath(import.meta.url));
const distDir = path.join(ROOT, "dist");

/** Copy `src` to `dst` only when size or mtime differ, preserving mtime so
 *  multi-hundred-MiB static payloads (dist/r/, pandoc.wasm, vendor/ort/) are
 *  not wiped and rewritten on every warm build. */
function syncFile(src: string, dst: string): boolean {
  const srcStat = statSync(src);
  if (existsSync(dst)) {
    try {
      const dstStat = statSync(dst);
      if (
        dstStat.isFile() &&
        dstStat.size === srcStat.size &&
        Math.abs(dstStat.mtimeMs - srcStat.mtimeMs) <= 2
      ) {
        return false;
      }
    } catch {}
  }
  mkdirSync(path.dirname(dst), { recursive: true });
  cpSync(src, dst, { force: true });
  try {
    utimesSync(dst, srcStat.atime, srcStat.mtime);
  } catch {}
  return true;
}

/** Recursively sync all files under `srcDir` into `dstDir`, recording every
 *  destination path into `expectedFiles` so stale files can be pruned cleanly. */
function syncDir(srcDir: string, dstDir: string, expectedFiles: Set<string>): { total: number; copied: number } {
  let total = 0;
  let copied = 0;
  if (!existsSync(srcDir)) return { total, copied };
  mkdirSync(dstDir, { recursive: true });
  for (const entry of readdirSync(srcDir)) {
    const s = path.join(srcDir, entry);
    const d = path.join(dstDir, entry);
    const st = statSync(s);
    if (st.isDirectory()) {
      const sub = syncDir(s, d, expectedFiles);
      total += sub.total;
      copied += sub.copied;
    } else if (st.isFile()) {
      total++;
      expectedFiles.add(path.resolve(d));
      if (syncFile(s, d)) copied++;
    }
  }
  return { total, copied };
}

/** Remove any stale files (and newly empty directories) under `dir` whose
 *  resolved path is not in `expectedFiles` (skipping freshly rebuilt `skipDirs`). */
function pruneStale(dir: string, expectedFiles: Set<string>, skipDirs: Set<string>): void {
  if (!existsSync(dir)) return;
  for (const entry of readdirSync(dir)) {
    const full = path.resolve(dir, entry);
    if (skipDirs.has(full)) continue;
    const st = statSync(full);
    if (st.isDirectory()) {
      pruneStale(full, expectedFiles, skipDirs);
      try {
        if (readdirSync(full).length === 0) rmSync(full, { recursive: true, force: true });
      } catch {}
    } else if (!expectedFiles.has(full)) {
      rmSync(full, { force: true });
    }
  }
}

/** Static import closure of the entry chunk (never the lazy route chunks):
 *  exactly what a first paint needs. */
function entryStaticChunks(dir: string, entry: string): string[] {
  const seen = new Set<string>();
  const walk = (file: string) => {
    if (seen.has(file)) return;
    seen.add(file);
    let source: string;
    try {
      source = readFileSyncImpl(path.join(dir, file), "utf8");
    } catch {
      return;
    }
    // STATIC imports only (`from "./x.js"` and bare side-effect imports).
    // `import("./x.js")` is a lazy route chunk and must stay off the preload
    // list, or the split ships anyway.
    for (const match of source.matchAll(/(?:(?:^|[;}\s])import\s*["']|from\s*["'])\.\/([^"']+\.js)["']/g)) {
      walk(match[1]!);
    }
  };
  walk(entry);
  return [...seen];
}

async function build() {
  mkdirSync(distDir, { recursive: true });
  const assetsDir = path.join(distDir, "assets");
  const workersDir = path.join(distDir, "workers");
  // Clean only the freshly emitted bundle dirs so stale content-hashed chunks
  // never linger, while keeping unchanged multi-hundred-MiB static assets warm.
  rmSync(assetsDir, { recursive: true, force: true });
  rmSync(workersDir, { recursive: true, force: true });
  mkdirSync(assetsDir, { recursive: true });
  mkdirSync(workersDir, { recursive: true });

  const ortWasmOnlyPlugin: import("bun").BunPlugin = {
    name: "ort-wasm-only",
    setup(b) {
      const wasmEntry = path.join(ROOT, "node_modules", "onnxruntime-web", "dist", "ort.wasm.bundle.min.mjs");
      b.onResolve({ filter: /^onnxruntime-web$/ }, () => ({ path: wasmEntry }));
    },
  };

  console.log("[build] Bundling dashboard SPA, workers, and vendored widget libs in parallel...");
  // Entry is the SCRIPT, not index.html. Bun's HTML entrypoint with
  // `splitting: true` emits an entry chunk that does not contain the module
  // the script tag pointed at (the document ended up booting an unrelated
  // shared chunk and the app never mounted). A JS entry produces a stable
  // `index.js` plus per-route chunks; the HTML shell is assembled below with
  // the hashed CSS/JS names injected.
  const [result, workerResult, voiceWorkerResult, voiceWorkletResult] = await Promise.all([
    Bun.build({
      entrypoints: [path.join(ROOT, "web", "src", "boot.tsx")],
      outdir: assetsDir,
      target: "browser",
      minify: true,
      // Route-level `lazy(() => import(...))` only becomes a separate request
      // when the bundler is allowed to split; without this every route ships in
      // the entry chunk and the split is a no-op.
      splitting: true,
      // Every output is content-addressed. A FIXED entry name collides with the
      // CSS that is emitted alongside it (same base name, different extension),
      // so the entry is hashed too and resolved from result.outputs below.
      naming: { entry: "[name]-[hash].[ext]", chunk: "chunk-[hash].[ext]", asset: "[name]-[hash].[ext]" },
      // No source maps in the published bundle: dist/ is served to the public
      // internet; a linked .map would expose the whole frontend source.
      sourcemap: "none",
      plugins: [iconifyPlugin, tailwindPlugin, solidPlugin],
    }),
    // History normalize worker (standalone, outside the SPA bundle).
    Bun.build({
      entrypoints: [path.join(ROOT, "web", "src", "indirect-code", "transcript", "history-worker.ts")],
      outdir: workersDir,
      target: "browser",
      minify: true,
      sourcemap: "none",
      plugins: [solidPlugin],
    }),
    // Voice ASR worker & AudioWorklet capture processor (standalone, outside the
    // SPA bundle so zero voice/ORT/Parakeet bytes enter the initial preload graph).
    Bun.build({
      entrypoints: [path.join(ROOT, "web", "src", "indirect-code", "voice", "voice-worker.ts")],
      outdir: workersDir,
      target: "browser",
      minify: true,
      sourcemap: "none",
      plugins: [ortWasmOnlyPlugin],
    }),
    Bun.build({
      entrypoints: [path.join(ROOT, "web", "src", "indirect-code", "voice", "voice-worklet.ts")],
      outdir: workersDir,
      target: "browser",
      minify: true,
      sourcemap: "none",
    }),
    // Generative UI sandbox libraries (d3, gsap, chart.js, three...) inlined
    // into widget frames — fingerprint-cached and parallelized.
    vendorGenUiLibs(),
  ]);

  if (!result.success) {
    console.error("[build] failed:");
    for (const log of result.logs) console.error(log);
    process.exit(1);
  }
  if (!workerResult.success) {
    console.error("[build] worker failed:");
    for (const log of workerResult.logs) console.error(log);
    process.exit(1);
  }
  if (!voiceWorkerResult.success) {
    console.error("[build] voice worker failed:");
    for (const log of voiceWorkerResult.logs) console.error(log);
    process.exit(1);
  }
  if (!voiceWorkletResult.success) {
    console.error("[build] voice worklet failed:");
    for (const log of voiceWorkletResult.logs) console.error(log);
    process.exit(1);
  }

  const emitted = result.outputs.map((output) => path.basename(output.path));

  const assetPath = (file: string) => `/assets/${path.basename(file)}`;
  const emittedEntry = result.outputs.find((output) => output.kind === "entry-point");
  const emittedStyle =
    result.outputs.find(
      (output) => output.kind === "asset" && /^boot-[^/\\]+\.css$/.test(path.basename(output.path)),
    ) ?? result.outputs.find((output) => output.kind === "asset" && output.path.endsWith(".css"));
  if (!emittedEntry) {
    console.error(`[build] no JavaScript entry was produced (saw: ${emitted.slice(0, 12).join(", ")})`);
    process.exit(1);
  }
  if (!emittedStyle) {
    console.error("[build] no stylesheet was produced");
    process.exit(1);
  }
  const entryFile = path.basename(emittedEntry.path);
  const styleFile = path.basename(emittedStyle.path);
  // Every chunk the entry statically imports is needed for first paint; ask
  // the browser to fetch them in parallel with the entry instead of after it.
  const preload = entryStaticChunks(assetsDir, entryFile).map(assetPath);

  const expectedFiles = new Set<string>();

  // Assemble the document from the source shell: the hashed bundle names are
  // only known after the build, and the inline pre-paint scripts must survive
  // byte-for-byte (their sha256 hashes are pinned in the CSP). Also inject
  // the PWA install surface behind <!--PWA-HEAD--> in one pass.
  {
    const sourceHtml = readFileSyncImpl(path.join(ROOT, "web", "index.html"), "utf8");
    const withoutAssets = sourceHtml
      .replace(/\s*<link rel="stylesheet" href="\.\/style\.tailwindcss\.css" \/>/, "")
      .replace(/\s*<script type="module" src="\.\/src\/index\.tsx"><\/script>/, "");
    if (withoutAssets === sourceHtml) {
      console.error("[build] index.html no longer matches the expected asset tags");
      process.exit(1);
    }
    const head = [
      `<link rel="stylesheet" crossorigin href="${assetPath(styleFile)}" />`,
      ...preload.map((href) => `<link rel="modulepreload" crossorigin href="${href}" />`),
      `<script type="module" crossorigin src="${assetPath(entryFile)}"></script>`,
    ].join("\n    ");
    const withAssets = withoutAssets.replace("</head>", `    ${head}\n  </head>`);
    if (!withAssets.includes(assetPath(entryFile)) || !withAssets.includes(assetPath(styleFile))) {
      console.error("[build] could not inject the built assets into index.html");
      process.exit(1);
    }
    if (!withAssets.includes("<!--PWA-HEAD-->")) {
      console.error("[build] PWA placeholder missing in dist/index.html");
      process.exit(1);
    }
    const pwaHead = [
      '<link rel="manifest" href="/manifest.webmanifest" />',
      '<link rel="apple-touch-icon" sizes="180x180" href="/apple-touch-icon.png" />',
    ].join("\n    ");
    const distHtml = path.join(distDir, "index.html");
    writeFileSyncImpl(distHtml, withAssets.replace("<!--PWA-HEAD-->", pwaHead));
    expectedFiles.add(path.resolve(distHtml));
    console.log("[build] PWA head injected into dist/index.html");
  }

  // Self-hosted ONNX Runtime Web WASM runtime (emitted to dist/vendor/ort/,
  // never copied into web/public/ so git stays free of runtime binaries).
  {
    const ortSrcDir = path.join(ROOT, "node_modules", "onnxruntime-web", "dist");
    const ortDestDir = path.join(distDir, "vendor", "ort");
    const ortFiles = ["ort-wasm-simd-threaded.wasm", "ort-wasm-simd-threaded.mjs"] as const;
    mkdirSync(ortDestDir, { recursive: true });
    let ortCopied = 0;
    for (const file of ortFiles) {
      const src = path.join(ortSrcDir, file);
      if (!existsSync(src)) {
        throw new Error(`Missing ${src}: run \`bun install\` to restore onnxruntime-web`);
      }
      const dst = path.join(ortDestDir, file);
      expectedFiles.add(path.resolve(dst));
      if (syncFile(src, dst)) ortCopied++;
    }
    console.log(
      `[build] onnxruntime-web WASM runtime -> dist/vendor/ort/ (${ortFiles.length} files, ${ortCopied} updated)`,
    );
  }

  // Self-hosted PDF.js worker, standard fonts, and CMap assets (emitted to
  // dist/vendor/pdfjs/, never copied into web/public/ so git stays lean).
  {
    const pdfSrcRoot = path.join(ROOT, "node_modules", "pdfjs-dist");
    const pdfDestDir = path.join(distDir, "vendor", "pdfjs");
    const workerSrc = path.join(pdfSrcRoot, "build", "pdf.worker.min.mjs");
    if (!existsSync(workerSrc)) {
      throw new Error(`Missing ${workerSrc}: run \`bun install\` to restore pdfjs-dist`);
    }
    const workerDst = path.join(pdfDestDir, "pdf.worker.min.mjs");
    expectedFiles.add(path.resolve(workerDst));
    const workerCopied = syncFile(workerSrc, workerDst) ? 1 : 0;

    const fontsSrc = path.join(pdfSrcRoot, "standard_fonts");
    if (!existsSync(fontsSrc)) {
      throw new Error(`Missing ${fontsSrc}: run \`bun install\` to restore pdfjs-dist`);
    }
    const fontsSync = syncDir(fontsSrc, path.join(pdfDestDir, "standard_fonts"), expectedFiles);

    const cmapsSrc = path.join(pdfSrcRoot, "cmaps");
    if (!existsSync(cmapsSrc)) {
      throw new Error(`Missing ${cmapsSrc}: run \`bun install\` to restore pdfjs-dist`);
    }
    const cmapsSync = syncDir(cmapsSrc, path.join(pdfDestDir, "cmaps"), expectedFiles);

    const totalPdf = 1 + fontsSync.total + cmapsSync.total;
    const copiedPdf = workerCopied + fontsSync.copied + cmapsSync.copied;
    console.log(
      `[build] pdfjs-dist worker/fonts/cmaps -> dist/vendor/pdfjs/ (${totalPdf} files, ${copiedPdf} updated)`,
    );
  }

  // Self-hosted KaTeX stylesheet and WOFF2 math fonts (emitted to
  // dist/vendor/katex/, never copied into web/public/ so git stays lean).
  {
    const katexSrcDir = path.join(ROOT, "node_modules", "katex", "dist");
    const katexDestDir = path.join(distDir, "vendor", "katex");
    const cssSrc = path.join(katexSrcDir, "katex.min.css");
    if (!existsSync(cssSrc)) {
      throw new Error(`Missing ${cssSrc}: run \`bun install\` to restore katex`);
    }
    const cssDst = path.join(katexDestDir, "katex.min.css");
    expectedFiles.add(path.resolve(cssDst));
    let katexCopied = syncFile(cssSrc, cssDst) ? 1 : 0;

    const fontsSrc = path.join(katexSrcDir, "fonts");
    if (!existsSync(fontsSrc)) {
      throw new Error(`Missing ${fontsSrc}: run \`bun install\` to restore katex`);
    }
    const fontsDst = path.join(katexDestDir, "fonts");
    mkdirSync(fontsDst, { recursive: true });
    let fontTotal = 0;
    for (const entry of readdirSync(fontsSrc)) {
      if (!entry.endsWith(".woff2")) continue;
      const src = path.join(fontsSrc, entry);
      if (!statSync(src).isFile()) continue;
      const dst = path.join(fontsDst, entry);
      expectedFiles.add(path.resolve(dst));
      fontTotal++;
      if (syncFile(src, dst)) katexCopied++;
    }
    console.log(
      `[build] katex css/woff2 fonts -> dist/vendor/katex/ (${1 + fontTotal} files, ${katexCopied} updated)`,
    );
  }

  // Static legal pages + any other public assets (served as-is by the backend).
  const webPublic = path.join(ROOT, "web", "public");
  if (existsSync(webPublic)) {
    const pubSync = syncDir(webPublic, distDir, expectedFiles);
    console.log(`[build] web/public -> dist/ (${pubSync.total} files, ${pubSync.copied} updated)`);
  }

  // Daemon releases into dist/r/ (public static: <gateway>/r/...).
  // Gateway-first updates/installs with zero new endpoints — static.ts
  // already hardens traversal/MIME/cache. No GitHub dependency.
  {
    const staged = path.join(ROOT, "web", "public", "r");
    const daemonDist = path.join(ROOT, "indirect-code-daemon", "dist");
    const dest = path.join(distDir, "r");
    mkdirSync(dest, { recursive: true });

    let rCount = 0;
    let rCopied = 0;
    const seen = new Set<string>();

    if (existsSync(staged)) {
      for (const f of readdirSync(staged)) {
        if (/^(indirect-(code|launcher)-|versions\.json|SHA256SUMS\.txt|indirect-code-install\.)/.test(f)) {
          const dst = path.join(dest, f);
          expectedFiles.add(path.resolve(dst));
          if (syncFile(path.join(staged, f), dst)) rCopied++;
          seen.add(f);
          rCount++;
        }
      }
    }

    if (existsSync(daemonDist)) {
      for (const f of readdirSync(daemonDist)) {
        if (!seen.has(f) && /^(indirect-(code|launcher)-|versions\.json|SHA256SUMS\.txt|indirect-code-install\.)/.test(f)) {
          const dst = path.join(dest, f);
          expectedFiles.add(path.resolve(dst));
          if (syncFile(path.join(daemonDist, f), dst)) rCopied++;
          rCount++;
        }
      }
    }

    if (rCount > 0) {
      console.log(`[build] daemon releases -> dist/r/ (${rCount} files, ${rCopied} updated)`);
    }
  }

  // Web Push Service Worker (vanilla, outside the bundle): must be served
  // from the site root so its scope covers the whole dashboard.
  const swSrc = path.join(ROOT, "web", "push-sw.js");
  if (existsSync(swSrc)) {
    const swDst = path.join(distDir, "push-sw.js");
    expectedFiles.add(path.resolve(swDst));
    syncFile(swSrc, swDst);
    console.log("[build] push-sw.js -> dist/ (turn-end push for closed tabs)");
  }

  // Prune any stale static files removed from web/public, vendor/ort, vendor/pdfjs, vendor/katex, or dist/r.
  pruneStale(distDir, expectedFiles, new Set([path.resolve(assetsDir), path.resolve(workersDir)]));

  // The versioned public asset is copied above, including in clean CI builds.
  if (!existsSync(path.join(distDir, "pandoc.wasm"))) {
    throw new Error("Missing web/public/pandoc.wasm: office conversion cannot be deployed");
  }
  console.log("[build] pandoc.wasm -> dist/ (office conversion enabled)");

  console.log(`[build] OK -> dist/ (${result.outputs.length} outputs)`);
  process.exit(0);
}

build();
