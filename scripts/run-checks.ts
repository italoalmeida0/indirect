#!/usr/bin/env bun
/**
 * scripts/run-checks.ts — unified parallel local validation gate.
 *
 * Runs typecheck, lint (eslint + unused exports), design-token hygiene, and
 * sharded Bun tests concurrently so developers get full validation in the
 * wall-clock time of the slowest gate instead of their sum.
 *
 * Usage:
 *   bun run check                # run all checks (typecheck, lint, tokens, tests)
 *   bun run check --no-test      # static checks only
 */
import path from "node:path";

const ROOT = path.resolve(import.meta.dir, "..");
const skipTests = process.argv.includes("--no-test");

interface CheckTask {
  name: string;
  cmd: string[];
}

const tasks: CheckTask[] = [
  { name: "typecheck", cmd: [process.execPath, "run", "typecheck"] },
  { name: "lint", cmd: [process.execPath, "run", "lint"] },
  { name: "design-tokens", cmd: [process.execPath, "scripts/check-design-tokens.ts"] },
];

if (!skipTests) {
  tasks.push({ name: "tests", cmd: [process.execPath, "scripts/test-bun-parallel.ts"] });
}

interface CheckResult {
  name: string;
  exitCode: number;
  durationMs: number;
  stdout: string;
  stderr: string;
}

async function runTask(task: CheckTask): Promise<CheckResult> {
  const started = performance.now();
  const proc = Bun.spawn(task.cmd, {
    cwd: ROOT,
    env: process.env,
    stdout: "pipe",
    stderr: "pipe",
  });
  const [stdout, stderr, exitCode] = await Promise.all([
    new Response(proc.stdout).text(),
    new Response(proc.stderr).text(),
    proc.exited,
  ]);
  const durationMs = performance.now() - started;
  const status = exitCode === 0 ? "PASS" : `FAIL (exit ${exitCode})`;
  console.log(`[check] ${task.name.padEnd(14)} ${status} (${(durationMs / 1000).toFixed(2)}s)`);
  return { name: task.name, exitCode, durationMs, stdout, stderr };
}

const totalStart = performance.now();
console.log(`[check] Running ${tasks.length} gates in parallel: ${tasks.map((t) => t.name).join(", ")}`);
const results = await Promise.all(tasks.map(runTask));
const totalSec = ((performance.now() - totalStart) / 1000).toFixed(2);

const failed = results.filter((r) => r.exitCode !== 0);
for (const r of failed) {
  console.error(`\n========== FAIL: ${r.name} (exit ${r.exitCode}) ==========`);
  if (r.stdout.trim()) console.error(r.stdout.trimEnd());
  if (r.stderr.trim()) console.error(r.stderr.trimEnd());
}

if (failed.length > 0) {
  console.error(`\n[check] FAILED ${failed.length}/${results.length} gate(s) in ${totalSec}s`);
  process.exit(1);
}

for (const r of results) {
  const lastLine = r.stdout
    .trim()
    .split(/\r?\n/)
    .filter((l) => l.trim().length > 0)
    .at(-1);
  if (lastLine) console.log(`  ${r.name}: ${lastLine}`);
}
console.log(`[check] All ${results.length} gates passed in ${totalSec}s`);
