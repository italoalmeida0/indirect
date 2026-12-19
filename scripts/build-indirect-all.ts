#!/usr/bin/env bun
// scripts/build-indirect-all.ts — build the shipped daemon assets.
//
// ONE multi-call binary per platform (boot + worker roles, see
// cmd/daemon/main.go), six platforms, all cross-built from the current host
// through the pinned zig toolchain (scripts/indirect-zig.ts) because the
// daemon links the prebuilt QuickJS static libraries in
// indirect-code-daemon/packages/qjs/lib:
//
//   linux   x86_64/aarch64 *-linux-musl   -> static, glibc-free, tags musl,static
//   darwin  x86_64/aarch64 *-macos        -> Mach-O, framework stubs + dynamic_lookup
//   windows x86_64/aarch64 *-windows-gnu  -> PE/COFF MinGW ABI
//
// The .a files are NOT recompiled here (that is the point of the late-link
// scheme): QuickJS ships prebuilt per target and this script only drives the
// linker, so no QuickJS source or C compiler for it is required.
import { createHash } from "node:crypto";
import { readdirSync, readFileSync, writeFileSync, mkdirSync, rmSync, statSync } from "node:fs";
import { availableParallelism } from "node:os";
import path from "node:path";
import { $ } from "bun";
import { ensureZig, macosFrameworkDir, macosLinkStubDir, zigCacheEnv } from "./indirect-zig";
import { verifyDaemonBinaryBuffer } from "./verify-daemon-binary";

const ROOT = path.resolve(import.meta.dir, "..");
const DAEMON_DIR = path.join(ROOT, "indirect-code-daemon");
const OUT = path.join(DAEMON_DIR, "dist");
mkdirSync(OUT, { recursive: true });

// 1. Version resolution: env override -> CLI arg -> versions.json -> package.json -> 1.0.0
let version = process.env.INDIRECT_VERSION || process.argv[2];
if (!version) {
  const versionsJsonPath = path.join(OUT, "versions.json");
  try {
    const data = JSON.parse(readFileSync(versionsJsonPath, "utf-8"));
    version = data?.daemon?.version;
  } catch {}
}
if (!version) {
  const pkgPath = path.join(ROOT, "package.json");
  try {
    const pkg = JSON.parse(readFileSync(pkgPath, "utf-8"));
    version = pkg.version;
  } catch {}
}
version = (version || "1.0.0").replace(/^v/, "").trim();

console.log(`==> Building Indirect Code v${version}`);

const daemonLdflags = `-s -w -X main.Version=${version} -X main.launcherVersion=${version}`;

interface Target {
  goos: string;
  goarch: string;
  /** zig -target triple: selects the ABI the matching libquickjs.a was built for. */
  triple: string;
  /** Build tags: linux musl builds are statically linked against musl. */
  tags: string;
  /** Go linker mode: the prebuilt archive is a foreign object, so external. */
  linkmode: string;
}

const TARGETS: Target[] = [
  { goos: "linux", goarch: "amd64", triple: "x86_64-linux-musl", tags: "musl,static", linkmode: "external" },
  { goos: "linux", goarch: "arm64", triple: "aarch64-linux-musl", tags: "musl,static", linkmode: "external" },
  { goos: "darwin", goarch: "amd64", triple: "x86_64-macos", tags: "netgo", linkmode: "external" },
  { goos: "darwin", goarch: "arm64", triple: "aarch64-macos", tags: "netgo", linkmode: "external" },
  { goos: "windows", goarch: "amd64", triple: "x86_64-windows-gnu", tags: "", linkmode: "external" },
  { goos: "windows", goarch: "arm64", triple: "aarch64-windows-gnu", tags: "", linkmode: "external" },
];

const zig = await ensureZig();
const frameworkDir = macosFrameworkDir(DAEMON_DIR);

function parseConcurrency(): number {
  const raw = process.env.INDIRECT_BUILD_CONCURRENCY ?? process.env.INDIRECT_BUILD_JOBS;
  if (raw) {
    const n = Number.parseInt(raw, 10);
    if (Number.isFinite(n) && n >= 1) return Math.min(TARGETS.length, n);
  }
  return Math.min(TARGETS.length, Math.min(4, Math.max(2, Math.floor(availableParallelism() / 2))));
}

const concurrency = parseConcurrency();
const perWorkerProcs = Math.max(2, Math.floor(availableParallelism() / concurrency));
const buildStartMs = Date.now();
console.log(`==> Cross-building ${TARGETS.length} targets (concurrency=${concurrency}, go -p=${perWorkerProcs})`);

async function buildTarget(target: Target): Promise<{ name: string; hash: string }> {
  const ext = target.goos === "windows" ? ".exe" : "";
  const name = `indirect-code-${target.goos}-${target.goarch}${ext}`;
  const outPath = path.join(OUT, name);
  // On Windows hosts, Go's cmd/link updateMachoOutFile (machoRewriteUuid)
  // keeps a.out open via defer while calling os.Remove + os.Rename(a.out~,
  // a.out), which NTFS rejects with ERROR_ACCESS_DENIED. Clearing -buildid=
  // on Windows skips the post-link rewrite while zig's LLD still emits LC_UUID.
  const hostDarwinFix = target.goos === "darwin" && process.platform === "win32" ? " -buildid=" : "";
  const ldflags = `${daemonLdflags} -linkmode ${target.linkmode}${hostDarwinFix}`;
  const env: Record<string, string> = {
    ...process.env,
    ...zigCacheEnv(target.triple, { isolate: true }),
    CGO_ENABLED: "1",
    GOOS: target.goos,
    GOARCH: target.goarch,
    CC: `${zig} cc -target ${target.triple}`,
  };
  if (target.goos === "darwin") {
    // Go links crypto/x509's CoreFoundation/Security frameworks and -lresolv
    // on darwin; cross-linking has no SDK, so the repo's stub .tbd descriptors
    // and libresolv stub archive satisfy the linker while dynamic_lookup defers
    // symbol binding to load time on macOS (the real frameworks/libSystem are there).
    const linkStubDir = macosLinkStubDir(DAEMON_DIR, target.goarch);
    env.CGO_LDFLAGS = `-F${frameworkDir} -L${linkStubDir} -Wl,-undefined,dynamic_lookup`;
  }
  const targetStartMs = Date.now();
  console.log(`==> ${name} (multi-call: boot + worker)`);
  // -buildvcs=false: the artifacts are committed to the repo, so their bytes
  // must depend on SOURCE and toolchain only. With VCS stamping on, every
  // rebuild after a new commit rewrites the binaries (and marks them
  // vcs.modified=true), making "did the release change?" impossible to answer
  // and the committed dist churn on every unrelated commit. The version the
  // updater reads is stamped by -X main.Version below.
  const args = ["go", "build", "-p", String(perWorkerProcs), "-trimpath", "-buildvcs=false", "-ldflags", ldflags, "-o", outPath];
  if (target.tags) args.push("-tags", target.tags);
  args.push("./cmd/daemon");
  const result = await $`${args}`.cwd(DAEMON_DIR).env(env).nothrow();
  if (result.exitCode !== 0) {
    console.error(`[${name}] ${result.stderr.toString()}`);
    throw new Error(`build failed for ${name}`);
  }
  // Single-pass read: verify object format/static linking/engine symbols AND
  // compute SHA256 from the same buffer instead of reading 196 MiB twice.
  const content = readFileSync(outPath);
  const report = verifyDaemonBinaryBuffer(outPath, content, target.goos, target.goarch);
  const hash = createHash("sha256").update(content).digest("hex");
  const extra =
    target.goos === "linux"
      ? "statically linked"
      : target.goos === "darwin"
        ? `${report.engineSymbols} engine symbols, frameworks: ${(report.dylibs ?? []).length}`
        : "PE";
  const elapsedS = ((Date.now() - targetStartMs) / 1000).toFixed(1);
  console.log(`    ok [${name}]: ${report.format}/${report.machine} (${extra}) in ${elapsedS}s`);
  return { name, hash };
}

const builtHashes = new Map<string, string>();
{
  let nextIdx = 0;
  let firstErr: unknown = null;
  const worker = async () => {
    while (firstErr === null) {
      const idx = nextIdx++;
      if (idx >= TARGETS.length) return;
      try {
        const res = await buildTarget(TARGETS[idx]!);
        builtHashes.set(res.name, res.hash);
      } catch (err) {
        if (firstErr === null) firstErr = err;
        return;
      }
    }
  };
  await Promise.all(Array.from({ length: concurrency }, () => worker()));
  if (firstErr !== null) throw firstErr;
}

// 2. Prune any deprecated versioned copies and legacy launcher duplicates
// (the multi-call binary replaced the separate launcher artifact).
for (const fn of readdirSync(OUT)) {
  if (/-v\d+\.\d+\.\d+/.test(fn) || fn.startsWith("indirect-launcher-")) {
    rmSync(path.join(OUT, fn), { force: true });
    console.log(`pruned ${fn}`);
  }
}

// 3. Compute SHA256 sums natively (reusing hashes already computed during
//    single-pass target verification; only auxiliary files are read here).
const sums: Record<string, string> = {};
const allFiles = readdirSync(OUT).sort();
const sumsLines: string[] = [];

for (const fn of allFiles) {
  if (fn.startsWith("indirect-code-") || fn.startsWith("indirect-launcher-")) {
    const hash = builtHashes.get(fn) ?? createHash("sha256").update(readFileSync(path.join(OUT, fn))).digest("hex");
    sums[fn] = hash;
    sumsLines.push(`${hash}  ${fn}`);
  }
}

writeFileSync(path.join(OUT, "SHA256SUMS.txt"), sumsLines.join("\n") + "\n");

// 4. Generate versions.json manifest. ONE artifact (the multi-call
// binary), ONE field: `daemon` carries the app assets — the update
// protocol has no separate launcher concept.
function getAssets(prefix: string) {
  const res: Record<string, string> = {};
  for (const fn of Object.keys(sums).sort()) {
    if (fn.startsWith(prefix + "-") && !fn.includes("-v")) {
      const key = fn.slice(prefix.length + 1).replace(/\.exe$/, "");
      res[key] = fn;
    }
  }
  return res;
}

const manifest = {
  daemon: {
    version,
    assets: getAssets("indirect-code"),
    sums,
  },
};

writeFileSync(path.join(OUT, "versions.json"), JSON.stringify(manifest, null, 2) + "\n");
console.log("==> versions.json:", version);

// 5. Sizes summary
console.log(`==> total cross-build time: ${((Date.now() - buildStartMs) / 1000).toFixed(1)}s`);
console.log("==> sizes:");
for (const fn of readdirSync(OUT)) {
  const st = statSync(path.join(OUT, fn));
  const mb = (st.size / (1024 * 1024)).toFixed(1);
  console.log(`  ${fn.padEnd(45)} ${mb.padStart(6)} MB`);
}
