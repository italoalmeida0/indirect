/**
 * Vendors the widget libraries used by generative_ui widgets into
 * web/public/vendor/gen-ui/ as ES modules, so widget documents can import
 * them by URL (served through /api/indirect-code/gen-ui/lib/) instead of
 * inlining a copy per document. One cached, shared file per library — the
 * widget sandbox stays offline-capable (CSP default-src 'none'; lib modules
 * are the only script sources besides the document nonce).
 *
 * d3 and leaflet have ESM-friendly packages; three, gsap and chart.js are
 * bundled to single-file ESM from the tiny entrypoints in
 * scripts/gen-ui-libs/ (each entry also assigns the classic global —
 * globalThis.d3 / gsap / Chart / THREE / L — for widget code that reads the
 * global instead of importing).
 *
 * Run via `bun run vendor:gen-ui` or automatically from build.ts. The
 * outputs are build artifacts (gitignored): every run regenerates them from
 * node_modules when inputs change (fingerprint-cached in .cache/gen-ui-vendor.hash).
 */
import { existsSync, mkdirSync, readdirSync, readFileSync, rmSync, statSync, writeFileSync } from "fs";
import path from "path";
import { fileURLToPath } from "url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const outDir = path.join(ROOT, "web", "public", "vendor", "gen-ui");
const cacheDir = path.join(ROOT, ".cache");
const fingerprintFile = path.join(cacheDir, "gen-ui-vendor.hash");

/**
 * Stylesheets embedded INTO a lib module (the module injects a <style> on
 * import): url(images/...) references are rewritten to data URIs so the
 * sandbox (img-src data: blob:) can render them offline. Embedding keeps the
 * widget doc CSS-free — `import * as L from "leaflet"` brings its style.
 */
const STYLED: { jsName: string; from: string; imagesDir: string }[] = [
  {
    jsName: "leaflet.js",
    from: path.join(ROOT, "node_modules", "leaflet", "dist", "leaflet.css"),
    imagesDir: path.join(ROOT, "node_modules", "leaflet", "dist", "images"),
  },
  {
    jsName: "xterm.js",
    from: path.join(ROOT, "node_modules", "@xterm", "xterm", "css", "xterm.css"),
    imagesDir: "",
  },
];

/**
 * Libraries bundled to single-file ESM via scripts/gen-ui-libs/entry-<name>.ts
 * (each entry re-exports the package and assigns globalThis.<global>).
 */
const BUNDLED: { name: string; entry: string; global: string; pkg: string; extraPkgs?: string[] }[] = [
  { name: "d3.js", entry: "entry-d3.ts", global: "d3", pkg: "d3" },
  { name: "gsap.js", entry: "entry-gsap.ts", global: "gsap", pkg: "gsap" },
  { name: "chart.js", entry: "entry-chart.ts", global: "Chart", pkg: "chart.js" },
  { name: "three.js", entry: "entry-three.ts", global: "THREE", pkg: "three" },
  { name: "leaflet.js", entry: "entry-map.ts", global: "L", pkg: "leaflet" },
  { name: "cannon-es.js", entry: "entry-cannon.ts", global: "CANNON", pkg: "cannon-es" },
  { name: "matter-js.js", entry: "entry-matter.ts", global: "Matter", pkg: "matter-js" },
  { name: "mnemonist.js", entry: "entry-mnemonist.ts", global: "mnemonist", pkg: "mnemonist" },
  { name: "obliterator.js", entry: "entry-obliterator.ts", global: "obliterator", pkg: "obliterator" },
  { name: "pandemonium.js", entry: "entry-pandemonium.ts", global: "pandemonium", pkg: "pandemonium" },
  {
    name: "graphology.js",
    entry: "entry-graphology.ts",
    global: "graphology",
    pkg: "graphology",
    extraPkgs: ["graphology-library"],
  },
  { name: "talisman.js", entry: "entry-talisman.ts", global: "talisman", pkg: "talisman" },
  {
    name: "xterm.js",
    entry: "entry-xterm.ts",
    global: "XTerm",
    pkg: "@xterm/xterm",
    extraPkgs: ["@xterm/addon-fit", "@xterm/addon-serialize", "@xterm/addon-unicode11"],
  },
];

/**
 * Every library module file the widget runtime may import, keyed by the
 * import specifier widget code writes (`import * as THREE from "three"`).
 * The import map maps these specifiers to the served module files.
 */
export const GEN_UI_LIB_FILES: Record<string, string> = {
  d3: "d3.js",
  gsap: "gsap.js",
  chart: "chart.js",
  "chart.js": "chart.js",
  "chart.js/auto": "chart.js",
  three: "three.js",
  "three/addons/controls/OrbitControls.js": "three.js",
  "three/addons/controls/OrbitControls": "three.js",
  "three/examples/jsm/controls/OrbitControls.js": "three.js",
  "three/examples/jsm/controls/OrbitControls": "three.js",
  "three/addons/environments/RoomEnvironment.js": "three.js",
  "three/addons/environments/RoomEnvironment": "three.js",
  "three/examples/jsm/environments/RoomEnvironment.js": "three.js",
  "three/examples/jsm/environments/RoomEnvironment": "three.js",
  "three/addons/geometries/RoundedBoxGeometry.js": "three.js",
  "three/addons/geometries/RoundedBoxGeometry": "three.js",
  "three/examples/jsm/geometries/RoundedBoxGeometry.js": "three.js",
  "three/examples/jsm/geometries/RoundedBoxGeometry": "three.js",
  leaflet: "leaflet.js",
  "cannon-es": "cannon-es.js",
  cannon: "cannon-es.js",
  "matter-js": "matter-js.js",
  matter: "matter-js.js",
  mnemonist: "mnemonist.js",
  obliterator: "obliterator.js",
  pandemonium: "pandemonium.js",
  graphology: "graphology.js",
  "graphology-library": "graphology.js",
  talisman: "talisman.js",
};

/**
 * Additional vendored library specifiers available ONLY to Personal Apps
 * (never exposed in Talk generative_ui widget import maps).
 */
export const APP_ONLY_LIB_FILES: Record<string, string> = {
  "@xterm/xterm": "xterm.js",
  xterm: "xterm.js",
  "@xterm/addon-fit": "xterm.js",
  "@xterm/addon-serialize": "xterm.js",
  "@xterm/addon-unicode11": "xterm.js",
};

function computeFingerprint(): string {
  const hasher = new Bun.CryptoHasher("sha256");
  hasher.update(`bun=${Bun.version}\0schema=v1\0`);
  try {
    hasher.update(readFileSync(fileURLToPath(import.meta.url)));
  } catch {}
  for (const lib of BUNDLED) {
    hasher.update(`\0lib=${lib.name}`);
    const entry = path.join(ROOT, "scripts", "gen-ui-libs", lib.entry);
    if (existsSync(entry)) hasher.update(readFileSync(entry));
    for (const pkgName of [lib.pkg, ...(lib.extraPkgs ?? [])]) {
      const pkgJson = path.join(ROOT, "node_modules", pkgName, "package.json");
      if (existsSync(pkgJson)) {
        try {
          const ver = JSON.parse(readFileSync(pkgJson, "utf8")).version ?? "";
          hasher.update(`@${pkgName}:${ver}`);
        } catch {}
      }
    }
  }
  for (const styled of STYLED) {
    if (existsSync(styled.from)) hasher.update(readFileSync(styled.from));
    if (styled.imagesDir && existsSync(styled.imagesDir)) {
      for (const img of readdirSync(styled.imagesDir).sort()) {
        const p = path.join(styled.imagesDir, img);
        try {
          const st = statSync(p);
          if (st.isFile()) hasher.update(`${img}:${st.size}:${Math.trunc(st.mtimeMs)}`);
        } catch {}
      }
    }
  }
  return hasher.digest("hex");
}

function missingOutputs(): string[] {
  const missing: string[] = [];
  for (const lib of BUNDLED) {
    const dest = path.join(outDir, lib.name);
    try {
      const st = statSync(dest);
      if (!st.isFile() || st.size === 0) missing.push(lib.name);
    } catch {
      missing.push(lib.name);
    }
  }
  return missing;
}

function allOutputsPresent(): boolean {
  return missingOutputs().length === 0;
}

function inlineStyle(lib: (typeof STYLED)[number]): string {
  if (!existsSync(lib.from)) {
    console.warn(`[vendor-gen-ui] missing ${lib.from}, skipping style for ${lib.jsName}`);
    return "";
  }
  const raw = readFileSync(lib.from, "utf8");
  if (!lib.imagesDir) return raw;
  return raw.replace(
    /url\((["']?)images\/([^)"']+)\1\)/g,
    (_m, _q, file: string) => {
      try {
        const data = readFileSync(path.join(lib.imagesDir, file)).toString("base64");
        const mime = file.endsWith(".svg") ? "image/svg+xml" : "image/png";
        return `url(data:${mime};base64,${data})`;
      } catch {
        return "url(about:blank)";
      }
    },
  );
}

/** Style-injection snippet appended to a lib module (runs on import). */
function styleInjection(css: string): string {
  if (!css) return "";
  return (
    "\n;(() => {\n" +
    '  const s = document.createElement("style");\n' +
    `  s.textContent = ${JSON.stringify(css)};\n` +
    "  (document.head || document.documentElement).appendChild(s);\n" +
    "})();\n"
  );
}

async function bundleLib(lib: { name: string; entry: string; global: string }): Promise<boolean> {
  const dest = path.join(outDir, lib.name);
  const tmpOut = path.join(cacheDir, "gen-ui-build", `${lib.name.replace(/[^A-Za-z0-9_.-]/g, "_")}-${process.pid}`);
  try {
    const entry = path.join(ROOT, "scripts", "gen-ui-libs", lib.entry);
    if (!existsSync(entry)) {
      console.warn(`[vendor-gen-ui] missing entry ${entry}, skipping ${lib.name}`);
      return false;
    }
    rmSync(tmpOut, { recursive: true, force: true });
    mkdirSync(tmpOut, { recursive: true });
    const result = await Bun.build({
      entrypoints: [entry],
      format: "esm",
      target: "browser",
      minify: true,
      naming: { entry: "[name].esm.js" },
      outdir: tmpOut,
    });
    if (!result.success) {
      console.warn(`[vendor-gen-ui] bundle failed for ${lib.name}:`, result.logs);
      if (existsSync(dest)) {
        console.log(`[vendor-gen-ui] keeping existing committed ${lib.name}`);
      }
      return false;
    }
    const bundled = await Bun.file(result.outputs[0].path).text();
    // Sanity: the module must close itself and expose its global.
    if (!/\bexport\s*\{/.test(bundled) && !/\bexport\s+default\b/.test(bundled)) {
      console.warn(`[vendor-gen-ui] ${lib.name}: no exports in bundle, skipping`);
      return false;
    }
    if (!bundled.includes(`globalThis.${lib.global}=`) && !bundled.includes(`globalThis.${lib.global} =`)) {
      console.warn(`[vendor-gen-ui] ${lib.name}: global ${lib.global} not assigned, skipping`);
      return false;
    }
    mkdirSync(outDir, { recursive: true });
    const styled = STYLED.find((s) => s.jsName === lib.name);
    const extra = styled ? styleInjection(inlineStyle(styled)) : "";
    await Bun.write(dest, bundled + extra);
    console.log(
      `[vendor-gen-ui] ${lib.name} (${((bundled.length + extra.length) / 1024).toFixed(0)} KB, ESM ${lib.global}${extra ? " + css" : ""})`,
    );
    return true;
  } catch (err) {
    if (existsSync(dest)) {
      console.warn(`[vendor-gen-ui] error bundling ${lib.name}, keeping existing committed file:`, err);
    } else {
      console.warn(`[vendor-gen-ui] error bundling ${lib.name}:`, err);
    }
    return false;
  } finally {
    rmSync(tmpOut, { recursive: true, force: true });
  }
}

export async function vendorGenUiLibs(): Promise<void> {
  mkdirSync(outDir, { recursive: true });
  const fp = computeFingerprint();
  if (process.env.INDIRECT_NO_VENDOR_CACHE !== "1" && allOutputsPresent() && existsSync(fingerprintFile)) {
    try {
      if (readFileSync(fingerprintFile, "utf8").trim() === fp) {
        console.log(`[vendor-gen-ui] up to date (${BUNDLED.length} libs cached)`);
        return;
      }
    } catch {}
  }
  const results = await Promise.all(BUNDLED.map((lib) => bundleLib(lib)));
  const failed = BUNDLED.filter((_lib, i) => !results[i]).map((lib) => lib.name);
  const missing = missingOutputs();
  if (!results.every(Boolean) || missing.length > 0) {
    const reasons: string[] = [];
    if (failed.length > 0) reasons.push(`failed to bundle: ${failed.join(", ")}`);
    if (missing.length > 0) reasons.push(`missing outputs: ${missing.join(", ")}`);
    throw new Error(`[vendor-gen-ui] ${reasons.join("; ")}`);
  }
  mkdirSync(cacheDir, { recursive: true });
  writeFileSync(fingerprintFile, `${fp}\n`, "utf8");
}

if (import.meta.main) await vendorGenUiLibs();
