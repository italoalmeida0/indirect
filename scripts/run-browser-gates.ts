#!/usr/bin/env bun
/**
 * scripts/run-browser-gates.ts — concurrent runner for independent browser UI
 * and daemon-protocol regression scripts.
 *
 * Every script uses isolated temp dirs and ephemeral `port: 0` servers, so they
 * execute safely in parallel under a bounded worker pool (default 4 in CI,
 * max(2, floor(cpus / 2)) locally). Shared `.cache/solid-babel/` and
 * `.cache/iconify/` caches (warmed by `build:web`) eliminate repeated Babel 7
 * and 3.67 MiB Iconify JSON parses across fixture builds.
 *
 * Usage:
 *   PLAYWRIGHT_MODULE=... bun scripts/run-browser-gates.ts [options]
 *
 * Options:
 *   --workers=N                  Override concurrency
 *   --suite=all|transcript|enterprise   Select gate group (default: all)
 *   --include-protocol           Also run scripts/test-indirect-daemon-protocol.ts in the same pool
 *   --enterprise-dir=<dir>       Directory for test-gateway-enterprise-ui.ts artifacts
 *   --enterprise-report=<path>   Report JSON path for test-gateway-enterprise-ui.ts
 *   --enterprise-samples=<N>     Sample count for test-gateway-enterprise-ui.ts (default: 12)
 */
import { existsSync } from "node:fs";
import { availableParallelism, tmpdir } from "node:os";
import path from "node:path";

const ROOT = path.resolve(import.meta.dir, "..");

interface GateSpec {
  name: string;
  suite: "transcript" | "enterprise" | "protocol";
  cmd: string[];
  env?: Record<string, string>;
}

function optionValue(args: string[], prefix: string): string | undefined {
  return args.find((a) => a.startsWith(prefix))?.slice(prefix.length);
}

function resolveNodePlaywrightModule(pwMod: string | undefined): string | undefined {
  if (!pwMod) return undefined;
  if (pwMod.endsWith("index.mjs")) {
    const cjs = pwMod.slice(0, -4) + ".js";
    if (existsSync(cjs)) return cjs;
  }
  return pwMod;
}

async function runGate(gate: GateSpec): Promise<{
  gate: GateSpec;
  exitCode: number;
  durationMs: number;
  stdout: string;
  stderr: string;
}> {
  const started = performance.now();
  const proc = Bun.spawn(gate.cmd, {
    cwd: ROOT,
    env: { ...process.env, ...gate.env },
    stdout: "pipe",
    stderr: "pipe",
  });
  const [stdout, stderr, exitCode] = await Promise.all([
    new Response(proc.stdout).text(),
    new Response(proc.stderr).text(),
    proc.exited,
  ]);
  const durationMs = performance.now() - started;
  const tag = exitCode === 0 ? "PASS" : `FAIL (exit ${exitCode})`;
  console.log(`[browser-gates] ${gate.name.padEnd(34)} ${tag} (${(durationMs / 1000).toFixed(2)}s)`);
  return { gate, exitCode, durationMs, stdout, stderr };
}

async function main() {
  const args = process.argv.slice(2);
  const suiteArg = (optionValue(args, "--suite=") || "all") as "all" | "transcript" | "enterprise";
  const includeProtocol = args.includes("--include-protocol");
  const workersOpt = optionValue(args, "--workers=") ?? process.env.BROWSER_GATE_WORKERS;
  const enterpriseDir =
    optionValue(args, "--enterprise-dir=") ||
    process.env.ENTERPRISE_UI_DIR ||
    path.join(process.env.RUNNER_TEMP || tmpdir(), "enterprise-ui");
  const enterpriseReport =
    optionValue(args, "--enterprise-report=") || path.join(enterpriseDir, "frontend-report.json");
  const enterpriseSamples = optionValue(args, "--enterprise-samples=") || "12";

  const bunExe = process.execPath;
  const pwModule = process.env.PLAYWRIGHT_MODULE;
  const nodePwModule = resolveNodePlaywrightModule(pwModule);

  const transcriptScripts = [
    "scripts/test-indirect-transcript-ui.ts",
    "scripts/test-indirect-composer-ui.ts",
    "scripts/test-indirect-bg-session-ui.ts",
    "scripts/test-indirect-flow-regressions-ui.ts",
    "scripts/test-indirect-settings-ui.ts",
    "scripts/test-indirect-mode-skills-ui.ts",
    "scripts/test-indirect-skills-flow-ui.ts",
    "scripts/test-indirect-office-ui.ts",
    "scripts/test-indirect-voice-ui.ts",
  ];

  const gates: GateSpec[] = [];

  if (suiteArg === "all" || suiteArg === "enterprise") {
    // Schedule the two heaviest full-SPA gates first so LPT scheduling starts them immediately.
    gates.push({
      name: "test-gateway-enterprise-ui",
      suite: "enterprise",
      cmd: [
        bunExe,
        "scripts/test-gateway-enterprise-ui.ts",
        `--samples=${enterpriseSamples}`,
        `--dir=${enterpriseDir}`,
        `--report=${enterpriseReport}`,
      ],
      env: {
        SMTP_HOST: "",
        BACKUP_INCLUDE_DAEMON: "false",
        BACKUP_INTERVAL_MINUTES: "0",
      },
    });
    gates.push({
      name: "test-gateway-financial-ui",
      suite: "enterprise",
      cmd: ["node", "--experimental-strip-types", "scripts/test-gateway-financial-ui.ts"],
      env: {
        SMTP_HOST: "",
        BACKUP_INCLUDE_DAEMON: "false",
        BACKUP_INTERVAL_MINUTES: "0",
        BUN_BIN: bunExe,
        ...(nodePwModule ? { PLAYWRIGHT_MODULE: nodePwModule } : {}),
      },
    });
  }

  if (includeProtocol) {
    gates.push({
      name: "test-indirect-daemon-protocol",
      suite: "protocol",
      cmd: [bunExe, "scripts/test-indirect-daemon-protocol.ts"],
    });
  }

  if (suiteArg === "all" || suiteArg === "transcript") {
    for (const script of transcriptScripts) {
      gates.push({
        name: path.basename(script, ".ts"),
        suite: "transcript",
        cmd: [bunExe, script],
      });
    }
  }

  const parsedWorkers = workersOpt ? Number.parseInt(workersOpt, 10) : NaN;
  const defaultWorkers = process.env.CI
    ? 4
    : Math.max(2, Math.floor(availableParallelism() / 2));
  const concurrency = Math.max(
    1,
    Math.min(gates.length, Number.isFinite(parsedWorkers) && parsedWorkers >= 1 ? parsedWorkers : defaultWorkers),
  );

  const started = performance.now();
  console.log(
    `[browser-gates] Running ${gates.length} gates (suite=${suiteArg}, concurrency=${concurrency})...`,
  );

  const results: Array<Awaited<ReturnType<typeof runGate>>> = [];
  let cursor = 0;
  const worker = async () => {
    for (;;) {
      const idx = cursor++;
      if (idx >= gates.length) return;
      const res = await runGate(gates[idx]!);
      results.push(res);
    }
  };
  await Promise.all(Array.from({ length: concurrency }, () => worker()));

  const wallSec = ((performance.now() - started) / 1000).toFixed(2);
  const failed = results.filter((r) => r.exitCode !== 0);
  const passed = results.length - failed.length;

  for (const f of failed) {
    console.error(`\n========== GATE FAILED: ${f.gate.name} (exit ${f.exitCode}) ==========`);
    if (f.stdout.trim()) console.error(f.stdout.trimEnd());
    if (f.stderr.trim()) console.error(f.stderr.trimEnd());
  }

  console.log(
    `\n[browser-gates] Summary: ${passed}/${results.length} passed, ${failed.length} failed in ${wallSec}s (concurrency=${concurrency})`,
  );
  if (failed.length > 0) process.exit(1);
}

await main();
