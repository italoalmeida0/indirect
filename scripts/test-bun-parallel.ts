#!/usr/bin/env bun
/**
 * scripts/test-bun-parallel.ts — sharded parallel `bun test` runner.
 *
 * Splits all Bun test files (`test/`, `web/`, `server/`, `shared/`, `plugins/`)
 * across bounded parallel `bun test` worker processes using Longest-Processing-Time
 * (LPT) bin packing. Each shard receives its own isolated temp `DATA_DIR` so
 * SQLite databases never contend, while sharing a single pre-resolved Obscura
 * lint browser binary (`OBSCURA_PATH`) so shards and spawned gateways never
 * re-download 75 MB per process.
 *
 * Usage:
 *   bun scripts/test-bun-parallel.ts                # auto worker count (4..6)
 *   bun scripts/test-bun-parallel.ts --workers=4    # explicit shard count
 *   bun scripts/test-bun-parallel.ts test/foo.test.ts ...
 */
import { existsSync, mkdirSync, mkdtempSync, readdirSync, rmSync, statSync } from "node:fs";
import { availableParallelism, homedir, tmpdir } from "node:os";
import path from "node:path";

const ROOT = path.resolve(import.meta.dir, "..");
const TEST_FILE_RE = /\.(test|spec)\.(ts|tsx|js|jsx)$/;
const SEARCH_ROOTS = ["test", "web", "server", "shared", "plugins"];
const IGNORE_DIRS = new Set([
  "node_modules",
  "dist",
  "data",
  ".git",
  ".cache",
  "indirect-code-daemon",
  "remote-code-ref",
  "tmp",
]);

// Known heavy integration/Obscura suites ranked by relative runtime weight so
// LPT bin-packing spreads slow suites evenly across shards.
const KNOWN_WEIGHTS: Record<string, number> = {
  "test/indirect-gen-ui-lint.test.ts": 100,
  "test/integration.test.ts": 95,
  "test/gateway-sqlite-contention.test.ts": 90,
  "test/gateway-contention.test.ts": 85,
  "test/security-gateway-net.test.ts": 85,
  "test/gateway-admission.test.ts": 75,
  "test/indirect-code.test.ts": 75,
  "test/security-auth-stepup.test.ts": 60,
  "test/gateway-backup.test.ts": 55,
  "test/gateway-user-import.test.ts": 55,
  "test/gateway-financial-projects.test.ts": 55,
  "test/billing.test.ts": 55,
  "test/security.test.ts": 55,
  "test/usage-retention.test.ts": 45,
  "test/push.test.ts": 45,
  "test/empirical_security.test.ts": 45,
  "test/analytics-rollup.test.ts": 45,
  "test/gateway-corporate-auth.test.ts": 45,
  "test/gateway-relay-revocation.test.ts": 40,
  "test/gateway-relay-bans.test.ts": 40,
  "test/gateway-enterprise.test.ts": 35,
  "test/indirect-gen-ui-sdk-attach.test.ts": 30,
};

function discoverTests(dir: string, acc: string[]): void {
  if (!existsSync(dir)) return;
  for (const entry of readdirSync(dir)) {
    if (IGNORE_DIRS.has(entry)) continue;
    const full = path.join(dir, entry);
    let st;
    try {
      st = statSync(full);
    } catch {
      continue;
    }
    if (st.isDirectory()) {
      discoverTests(full, acc);
    } else if (TEST_FILE_RE.test(entry)) {
      acc.push(path.relative(ROOT, full).replaceAll("\\", "/"));
    }
  }
}

function fileWeight(rel: string): number {
  const known = KNOWN_WEIGHTS[rel];
  if (known !== undefined) return known;
  try {
    const kb = Math.max(1, Math.round(statSync(path.join(ROOT, rel)).size / 2048));
    if (rel.startsWith("test/gateway-") || rel.startsWith("test/security-")) return Math.max(20, kb);
    return kb;
  } catch {
    return 1;
  }
}

function packShards(files: string[], workerCount: number): string[][] {
  const count = Math.max(1, Math.min(workerCount, files.length));
  const shards: Array<{ files: string[]; load: number }> = Array.from({ length: count }, () => ({
    files: [],
    load: 0,
  }));
  const weighted = files
    .map((f) => ({ file: f, weight: fileWeight(f) }))
    .sort((a, b) => b.weight - a.weight || a.file.localeCompare(b.file));
  for (const item of weighted) {
    let best = shards[0]!;
    for (let i = 1; i < shards.length; i++) {
      if (shards[i]!.load < best.load) best = shards[i]!;
    }
    best.files.push(item.file);
    best.load += item.weight;
  }
  return shards.map((s) => s.files).filter((s) => s.length > 0);
}

function resolveDefaultWorkers(fileCount: number): number {
  const envRaw = process.env.BUN_TEST_WORKERS;
  if (envRaw) {
    const parsed = Number.parseInt(envRaw, 10);
    if (Number.isFinite(parsed) && parsed >= 1) return Math.min(fileCount, parsed);
  }
  const cpus = availableParallelism();
  const target = process.env.CI
    ? Math.min(4, Math.max(2, cpus))
    : Math.min(6, Math.max(4, Math.floor(cpus / 2)));
  return Math.max(1, Math.min(fileCount, Math.min(cpus, target)));
}

async function resolveSharedObscura(): Promise<string | undefined> {
  if (process.env.OBSCURA_PATH?.trim() && existsSync(process.env.OBSCURA_PATH.trim())) {
    return process.env.OBSCURA_PATH.trim();
  }
  const binName = process.platform === "win32" ? "obscura.exe" : "obscura";
  const cacheBase =
    process.env.XDG_CACHE_HOME ??
    (process.platform === "win32"
      ? (process.env.LOCALAPPDATA ?? path.join(homedir(), "AppData", "Local"))
      : path.join(homedir(), ".cache"));
  const persistentDataDir = path.join(cacheBase, "indirect-code", "obscura-data");
  const candidates = [
    path.join(ROOT, ".tools", "obscura", binName),
    path.join(persistentDataDir, "obscura", binName),
    path.join(ROOT, "data", "test", "obscura", binName),
    path.join(ROOT, "data", "obscura", binName),
  ];
  for (const cand of candidates) {
    if (existsSync(cand)) return cand;
  }
  // Pre-fetch Obscura once into a persistent user cache dir so parallel shards
  // and 68+ spawned test gateways never race to download 75 MB per temp DATA_DIR.
  mkdirSync(persistentDataDir, { recursive: true });
  const proc = Bun.spawn(
    [
      process.execPath,
      "-e",
      'import { ensureObscuraBrowser } from "./server/routes/obscura"; const p = await ensureObscuraBrowser(); process.stdout.write(p);',
    ],
    {
      cwd: ROOT,
      env: { ...process.env, NODE_ENV: "test", DATA_DIR: persistentDataDir },
      stdout: "pipe",
      stderr: "pipe",
    },
  );
  const [out, err, code] = await Promise.all([
    new Response(proc.stdout).text(),
    new Response(proc.stderr).text(),
    proc.exited,
  ]);
  const resolved = out.trim().split(/\r?\n/).at(-1)?.trim();
  if (code === 0 && resolved && existsSync(resolved)) return resolved;
  if (err.trim()) {
    console.warn(`[test-parallel] obscura pre-resolve skipped: ${err.trim().slice(0, 200)}`);
  }
  return undefined;
}

interface ShardResult {
  index: number;
  files: string[];
  exitCode: number;
  durationMs: number;
  stdout: string;
  stderr: string;
  passed: number;
  failed: number;
  skipped: number;
}

function parseCounts(text: string): { passed: number; failed: number; skipped: number } {
  const passMatches = [...text.matchAll(/^\s*(\d+)\s+pass\b/gm)];
  const failMatches = [...text.matchAll(/^\s*(\d+)\s+fail\b/gm)];
  const skipMatches = [...text.matchAll(/^\s*(\d+)\s+skip\b/gm)];
  const last = (arr: RegExpMatchArray[]) => (arr.length > 0 ? Number.parseInt(arr.at(-1)![1]!, 10) : 0);
  return { passed: last(passMatches), failed: last(failMatches), skipped: last(skipMatches) };
}

async function cleanupDir(dir: string): Promise<void> {
  for (let i = 0; i < 6; i++) {
    try {
      rmSync(dir, { recursive: true, force: true, maxRetries: 5, retryDelay: 50 });
      return;
    } catch {
      await Bun.sleep(100);
    }
  }
}

async function runShard(
  index: number,
  files: string[],
  obscuraPath: string | undefined,
  extraBunArgs: string[],
): Promise<ShardResult> {
  const shardDir = mkdtempSync(path.join(tmpdir(), `indirect-test-shard-${index + 1}-`));
  const started = performance.now();
  try {
    const env: Record<string, string | undefined> = {
      ...process.env,
      DATA_DIR: shardDir,
      INDIRECT_SKIP_VOICE_MODEL_DOWNLOAD: "1",
      USAGE_FLUSH_DELAY_MS: process.env.USAGE_FLUSH_DELAY_MS ?? "25",
    };
    if (obscuraPath && !env.OBSCURA_PATH) {
      env.OBSCURA_PATH = obscuraPath;
    }
    const hasTimeoutFlag = extraBunArgs.some(
      (arg) => arg === "--timeout" || arg.startsWith("--timeout="),
    );
    const bunArgs = hasTimeoutFlag
      ? ["test", ...extraBunArgs, ...files]
      : ["test", "--timeout=15000", ...extraBunArgs, ...files];
    const proc = Bun.spawn([process.execPath, ...bunArgs], {
      cwd: ROOT,
      env,
      stdout: "pipe",
      stderr: "pipe",
    });
    const [stdout, stderr, exitCode] = await Promise.all([
      new Response(proc.stdout).text(),
      new Response(proc.stderr).text(),
      proc.exited,
    ]);
    const durationMs = performance.now() - started;
    const combined = `${stdout}\n${stderr}`;
    const counts = parseCounts(combined);
    const status = exitCode === 0 ? "PASS" : `FAIL (exit ${exitCode})`;
    console.log(
      `[shard ${index + 1}] ${status} — ${files.length} files, ${counts.passed} pass` +
        (counts.failed ? `, ${counts.failed} fail` : "") +
        ` (${(durationMs / 1000).toFixed(2)}s)`,
    );
    return { index, files, exitCode, durationMs, stdout, stderr, ...counts };
  } finally {
    await cleanupDir(shardDir);
  }
}

async function main() {
  let explicitWorkers: number | undefined;
  const fileFilters: string[] = [];
  const extraBunArgs: string[] = [];

  for (const arg of process.argv.slice(2)) {
    if (arg.startsWith("--workers=")) {
      const n = Number.parseInt(arg.slice("--workers=".length), 10);
      if (Number.isFinite(n) && n >= 1) explicitWorkers = n;
    } else if (arg.startsWith("-")) {
      extraBunArgs.push(arg);
    } else {
      fileFilters.push(arg.replaceAll("\\", "/"));
    }
  }

  let files: string[] = [];
  for (const rootDir of SEARCH_ROOTS) {
    discoverTests(path.join(ROOT, rootDir), files);
  }
  files.sort();

  if (fileFilters.length > 0) {
    files = files.filter((f) => fileFilters.some((flt) => f === flt || f.includes(flt)));
  }
  if (files.length === 0) {
    console.error("[test-parallel] No matching test files found.");
    process.exit(1);
  }

  const workers = explicitWorkers ? Math.min(files.length, explicitWorkers) : resolveDefaultWorkers(files.length);
  const shards = packShards(files, workers);
  const obscuraPath = await resolveSharedObscura();

  const t0 = performance.now();
  console.log(
    `[test-parallel] Running ${files.length} test files across ${shards.length} shards` +
      (obscuraPath ? ` (shared obscura: ${path.basename(obscuraPath)})` : "") +
      "...",
  );

  const results = await Promise.all(
    shards.map((shardFiles, idx) => runShard(idx, shardFiles, obscuraPath, extraBunArgs)),
  );
  const wallSec = ((performance.now() - t0) / 1000).toFixed(2);

  const totalPass = results.reduce((s, r) => s + r.passed, 0);
  const totalFail = results.reduce((s, r) => s + r.failed, 0);
  const totalSkip = results.reduce((s, r) => s + r.skipped, 0);
  const failedShards = results.filter((r) => r.exitCode !== 0);

  for (const r of failedShards) {
    console.error(`\n========== SHARD ${r.index + 1} FAILED (exit ${r.exitCode}) ==========`);
    console.error(`Files: ${r.files.join(", ")}`);
    if (r.stdout.trim()) console.error(r.stdout.trimEnd());
    if (r.stderr.trim()) console.error(r.stderr.trimEnd());
  }

  console.log(
    `\n[test-parallel] Summary: ${totalPass} pass, ${totalFail} fail` +
      (totalSkip ? `, ${totalSkip} skip` : "") +
      ` across ${files.length} files in ${wallSec}s (${shards.length} shards)`,
  );

  if (failedShards.length > 0) {
    process.exit(1);
  }
}

await main();
