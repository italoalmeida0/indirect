/**
 * Obscura lint browser management (server side).
 *
 * The widget lint runs model-authored code in a REAL browser process —
 * Obscura (https://github.com/h4ckf0r0day/obscura), a headless browser
 * whose pages have no `process`, no `require` and no gateway access. That
 * isolation is the point: the old happy-dom worker ran untrusted code in
 * the gateway's own JS context (env vars, fs, sockets).
 *
 * The binary is resolved in order:
 *
 *   1. `OBSCURA_PATH` (explicit override)
 *   2. `OBSCURA_ARCHIVE` (a local release archive, for air-gapped installs)
 *   3. `<repo>/.tools/obscura/obscura` (dev checkout)
 *   4. `<DATA_DIR>/obscura/obscura` (installed here)
 *   5. `obscura` on PATH
 *
 * When missing, the gateway downloads the PINNED `-stealth` release from
 * GitHub, verifies its SHA-256 against the table below, and unpacks the whole
 * archive (the release ships `obscura` plus a `obscura-worker` helper) into
 * DATA_DIR. There is NO fallback: without the browser the lint fails loudly
 * instead of quietly downgrading.
 *
 * Extraction is done in-process by server/archive.ts. It must NOT use
 * Bun.Archive: on Bun 1.3.x and 1.4.x that API rejects a valid ZIP with
 * "Unrecognized archive format", which is exactly the Windows release
 * format, so the automated install failed on Windows.
 */
import { existsSync, mkdirSync, chmodSync, writeFileSync, readFileSync, readdirSync } from "node:fs";
import path from "node:path";
import { DATA_DIR } from "../config";
import { archiveEntries, detectArchiveFormat } from "../archive";

/** Pinned release. Bumping the version requires refreshing the hashes; the
 *  verifier below refuses an asset whose digest does not match. */
export const OBSCURA_VERSION = "0.2.9";
const RELEASE_BASE = `https://github.com/h4ckf0r0day/obscura/releases/download/v${OBSCURA_VERSION}`;

interface ReleaseAsset {
  file: string;
  sha256: string;
  /** Primary executable inside the archive. */
  binary: string;
}

/**
 * SHA-256 of every published `-stealth` asset for the pinned version
 * (verified against the real downloads). A platform absent from this table
 * is refused instead of installed unverified.
 */
export const OBSCURA_ASSETS: Record<string, ReleaseAsset> = {
  "linux-x64": {
    file: "obscura-x86_64-linux-stealth.tar.gz",
    sha256: "4404ed0ca6f96152a1f57aae2dc3dd41e138da16ac5182d03cdec97a2de28d2f",
    binary: "obscura",
  },
  "linux-arm64": {
    file: "obscura-aarch64-linux-stealth.tar.gz",
    sha256: "9095f97a6d6c6dfed88a95bc8ee2eb91d2a7d002dbe9f25d64d511a7cc7657ea",
    binary: "obscura",
  },
  "darwin-x64": {
    file: "obscura-x86_64-macos-stealth.tar.gz",
    sha256: "5631003d84d03a572804bb7e2396d141b1512d09c2571ed83ad8368cf8a9fa34",
    binary: "obscura",
  },
  "darwin-arm64": {
    file: "obscura-aarch64-macos-stealth.tar.gz",
    sha256: "6b45f77a990d68713b5bbc3b36e0e2624cd5b67db8e3f7374b63983e58be0f75",
    binary: "obscura",
  },
  "win32-x64": {
    file: "obscura-x86_64-windows-stealth.zip",
    sha256: "be01f311fa7cd534d1d3eee4233868f856d3d24238d9f44f4a5c6a0a09b61646",
    binary: "obscura.exe",
  },
};

export function obscuraPlatformKey(platform = process.platform, arch = process.arch): string {
  // Windows on ARM executes the same pinned x64 Obscura release through its
  // OS compatibility layer. This is still Obscura, not a fallback browser.
  if (platform === "win32" && arch === "arm64") return "win32-x64";
  return `${platform}-${arch === "arm64" ? "arm64" : "x64"}`;
}

function releaseAsset(): ReleaseAsset {
  const key = obscuraPlatformKey();
  const asset = OBSCURA_ASSETS[key];
  if (!asset) throw new Error(`obscura: unsupported platform ${key} (supported: ${Object.keys(OBSCURA_ASSETS).join(", ")})`);
  return asset;
}

function installDir(): string {
  return path.join(DATA_DIR, "obscura");
}

function candidatePaths(binary: string): string[] {
  return [path.resolve(import.meta.dir, "..", "..", ".tools", "obscura", binary), path.join(installDir(), binary)];
}

let resolved: string | null = null;
let ensurePromise: Promise<string> | null = null;

/** Finds (or downloads) the obscura binary. Cached per process. */
export function ensureObscuraBrowser(): Promise<string> {
  if (resolved && existsSync(resolved)) return Promise.resolve(resolved);
  if (!ensurePromise) {
    ensurePromise = doEnsure().catch((e) => {
      ensurePromise = null; // retry on the next lint
      throw e;
    });
  }
  return ensurePromise;
}

/**
 * The binary must actually EXECUTE (not just exist): a glibc build on a
 * musl/distroless image fails at posix_spawn with a bare ENOENT. Probe once
 * so the failure says what to fix instead of surfacing inside a lint.
 */
function probeBinary(binaryPath: string): void {
  let probe;
  try {
    probe = Bun.spawnSync([binaryPath, "--version"]);
  } catch (e) {
    throw new Error(
      `obscura at ${binaryPath} cannot start: ${e instanceof Error ? e.message : String(e)} — ` +
      `the release binary needs glibc (ld-linux). Run the gateway on a glibc base image ` +
      `(e.g. debian:slim), install gcompat on Alpine, or point OBSCURA_PATH at a working binary`,
      { cause: e },
    );
  }
  if (probe.exitCode !== 0) {
    throw new Error(
      `obscura at ${binaryPath} exited ${probe.exitCode} on --version: ` +
      `${probe.stderr.toString().trim().slice(0, 200)} — the release binary needs glibc; ` +
      `use a glibc base image (e.g. debian:slim), install gcompat on Alpine, or set OBSCURA_PATH`,
    );
  }
}

/** Accept an existing executable: probe, remember, return. */
function accept(binaryPath: string): string {
  probeBinary(binaryPath);
  resolved = binaryPath;
  return binaryPath;
}

function sha256(bytes: Uint8Array): string {
  return Bun.CryptoHasher.hash("sha256", new Uint8Array(bytes), "hex");
}

/**
 * Unpack every member of the archive into `dir`. The release ships more than
 * one executable (obscura + obscura-worker); extracting only the entry point
 * left a half-installed browser. Member paths are confined to `dir`.
 */
async function installArchive(raw: Uint8Array, dir: string, asset: ReleaseAsset): Promise<string> {
  if (detectArchiveFormat(raw) === null) throw new Error("obscura archive is not a zip, tar or tar.gz");
  const entries = archiveEntries(raw);
  if (entries.length === 0) throw new Error("obscura archive is empty");
  // Resolve once: DATA_DIR may be relative, and the confinement check below
  // compares absolute paths only.
  const root = path.resolve(dir);
  mkdirSync(root, { recursive: true });
  let installed = 0;
  let sinceYield = 0;
  for (const entry of entries) {
    // The release bundles are ~75 MB. Decompressing and writing them in one
    // synchronous burst blocks the event loop for over a second — during boot
    // that stalls the first health checks. Yield between members.
    if (sinceYield > 0 && sinceYield % 32 === 0) await Bun.sleep(0);
    const normalized = entry.name.replace(/\\/g, "/");
    if (normalized.endsWith("/")) continue;
    const target = path.resolve(root, normalized);
    if (target !== root && !target.startsWith(root + path.sep)) {
      throw new Error(`obscura archive member escapes the install directory: ${entry.name}`);
    }
    const bytes = await entry.read();
    mkdirSync(path.dirname(target), { recursive: true });
    writeFileSync(target, bytes);
    if (process.platform !== "win32") {
      try { chmodSync(target, 0o755); } catch {}
    }
    installed++;
    sinceYield++;
  }
  if (installed === 0) throw new Error("obscura archive contained no files");
  const binaryPath = path.join(root, asset.binary);
  if (!existsSync(binaryPath)) throw new Error(`obscura archive did not contain ${asset.binary}`);
  return accept(binaryPath);
}

/** Read an operator-provided archive (air-gapped install), verifying nothing:
 *  the operator owns that file. */
async function installLocalArchive(archivePath: string): Promise<string> {
  const asset = releaseAsset();
  const raw = new Uint8Array(readFileSync(archivePath));
  console.log(`[gen-ui] installing obscura from ${archivePath}`);
  return installArchive(raw, installDir(), asset);
}

function matchesPinnedVersion(binaryPath: string): boolean {
  const stampPath = path.join(path.dirname(binaryPath), ".version");
  if (existsSync(stampPath)) {
    try {
      if (readFileSync(stampPath, "utf8").trim() === OBSCURA_VERSION) return true;
    } catch {}
  }
  try {
    const probe = Bun.spawnSync([binaryPath, "--version"]);
    if (probe.exitCode === 0 && probe.stdout.toString().includes(OBSCURA_VERSION)) {
      return true;
    }
  } catch {}
  return false;
}

async function doEnsure(): Promise<string> {
  const asset = releaseAsset();
  const override = process.env.OBSCURA_PATH?.trim();
  if (override && existsSync(override)) return accept(override);

  const localArchive = process.env.OBSCURA_ARCHIVE?.trim();
  if (localArchive && existsSync(localArchive)) return installLocalArchive(localArchive);

  let staleCandidate: string | null = null;
  for (const candidate of candidatePaths(asset.binary)) {
    if (!existsSync(candidate)) continue;
    if (matchesPinnedVersion(candidate)) return accept(candidate);
    if (!staleCandidate) staleCandidate = candidate;
  }

  // PATH lookup as the last static option (sync check only — spawn probe).
  const which = Bun.spawnSync([process.platform === "win32" ? "where" : "which", asset.binary]);
  if (which.exitCode === 0) {
    const found = which.stdout.toString().split(/\r?\n/)[0]!.trim();
    if (found && existsSync(found)) {
      if (matchesPinnedVersion(found)) return accept(found);
      if (!staleCandidate) staleCandidate = found;
    }
  }

  const url = `${RELEASE_BASE}/${asset.file}`;
  const dir = installDir();
  mkdirSync(dir, { recursive: true });
  console.log(`[gen-ui] downloading obscura ${OBSCURA_VERSION} lint browser → ${dir}`);
  let res: Response;
  try {
    res = await fetch(url, { redirect: "follow" });
  } catch (err) {
    if (staleCandidate) {
      console.warn(`[gen-ui] obscura ${OBSCURA_VERSION} download failed; keeping existing binary at ${staleCandidate}`);
      return accept(staleCandidate);
    }
    throw err;
  }
  if (!res.ok) {
    if (staleCandidate) {
      console.warn(`[gen-ui] obscura ${OBSCURA_VERSION} download returned HTTP ${res.status}; keeping existing binary at ${staleCandidate}`);
      return accept(staleCandidate);
    }
    throw new Error(`obscura download failed: HTTP ${res.status} from ${url}`);
  }
  const packed = new Uint8Array(await res.arrayBuffer());
  const digest = sha256(packed);
  if (digest !== asset.sha256) {
    throw new Error(
      `obscura download failed integrity verification: expected sha256 ${asset.sha256}, got ${digest}. ` +
      `Refusing to install. Set OBSCURA_ARCHIVE to a trusted local archive or OBSCURA_PATH to a working binary.`,
    );
  }
  const binaryPath = await installArchive(packed, dir, asset);
  try { writeFileSync(path.join(path.resolve(dir), ".version"), `${OBSCURA_VERSION}\n`); } catch {}
  const files = readdirSync(dir).filter((name) => !name.startsWith("."));
  console.log(`[gen-ui] obscura ${OBSCURA_VERSION} ready (${(packed.length / 1_000_000).toFixed(0)} MB archive, ${files.length} files)`);
  return binaryPath;
}
