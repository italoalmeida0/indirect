#!/usr/bin/env bun
// scripts/test-daemon-race-docker.ts — run Linux CGO `go vet` + `go test -race -count=1`
// inside golang:1.26-bookworm with persistent named Docker volumes for GOMODCACHE and
// GOCACHE, streaming a filtered tar of indirect-code-daemon/ into /tmp/d (never
// polluting the host repository or copying dist/, bin/, or non-Linux QuickJS archives).
//
// Usage:
//   bun scripts/test-daemon-race-docker.ts [--pkg=<pattern>] [--timeout=1200s] [--image=golang:1.26-bookworm] [-- <extra go test args>]
import { readdirSync, readFileSync, statSync } from "node:fs";
import path from "node:path";

const ROOT = path.resolve(import.meta.dir, "..");
const DAEMON_DIR = path.join(ROOT, "indirect-code-daemon");

const DEFAULT_IMAGE = process.env.INDIRECT_DOCKER_GO_IMAGE ?? "golang:1.26-bookworm";
const DEFAULT_TIMEOUT = "1200s";
const VOLUME_MODCACHE = "indirect-go-modcache";
const VOLUME_RACE_CACHE = "indirect-go-race-cache";

interface Options {
  pkgs: string[];
  timeout: string;
  image: string;
  extraTestArgs: string[];
}

function printUsage(): void {
  console.log(`Usage: bun scripts/test-daemon-race-docker.ts [options] [-- <extra go test args>]

Options:
  --pkg=<pattern>      Go package pattern to vet & test (repeatable; default: ./...)
  --pkg <pattern>      Same as --pkg=<pattern>
  --timeout=<dur>      go test -timeout value (default: ${DEFAULT_TIMEOUT})
  --image=<image>      Docker image (default: ${DEFAULT_IMAGE})
  -h, --help           Show this help message

Named Docker volumes (created automatically if absent):
  ${VOLUME_MODCACHE}   -> /go/pkg/mod
  ${VOLUME_RACE_CACHE} -> /root/.cache/go-build`);
}

function parseArgs(argv: string[]): Options {
  const pkgs: string[] = [];
  let timeout = DEFAULT_TIMEOUT;
  let image = DEFAULT_IMAGE;
  const extraTestArgs: string[] = [];
  let passthrough = false;

  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    if (passthrough) {
      extraTestArgs.push(arg);
      continue;
    }
    if (arg === "--") {
      passthrough = true;
      continue;
    }
    if (arg === "-h" || arg === "--help") {
      printUsage();
      process.exit(0);
    }
    if (arg.startsWith("--pkg=")) {
      const val = arg.slice("--pkg=".length).trim();
      if (val) pkgs.push(val);
      continue;
    }
    if (arg === "--pkg") {
      const next = argv[++i];
      if (!next) throw new Error("--pkg requires a package pattern");
      pkgs.push(next.trim());
      continue;
    }
    if (arg.startsWith("--timeout=")) {
      timeout = arg.slice("--timeout=".length).trim() || DEFAULT_TIMEOUT;
      continue;
    }
    if (arg === "--timeout") {
      const next = argv[++i];
      if (!next) throw new Error("--timeout requires a duration");
      timeout = next.trim();
      continue;
    }
    if (arg.startsWith("--image=")) {
      image = arg.slice("--image=".length).trim() || DEFAULT_IMAGE;
      continue;
    }
    if (arg === "--image") {
      const next = argv[++i];
      if (!next) throw new Error("--image requires an image name");
      image = next.trim();
      continue;
    }
    if (arg.startsWith("-")) {
      extraTestArgs.push(arg);
      continue;
    }
    pkgs.push(arg);
  }

  return {
    pkgs: pkgs.length > 0 ? pkgs : ["./..."],
    timeout,
    image,
    extraTestArgs,
  };
}

function shouldExcludeRelPath(relPosix: string): boolean {
  if (relPosix === "dist" || relPosix.startsWith("dist/")) return true;
  if (relPosix === "bin" || relPosix.startsWith("bin/")) return true;
  if (relPosix === ".git" || relPosix.startsWith(".git/")) return true;
  if (relPosix.startsWith("packages/qjs/lib/")) {
    const seg = relPosix.slice("packages/qjs/lib/".length).split("/")[0] ?? "";
    if (
      seg.includes("darwin") ||
      seg.includes("macos") ||
      seg.includes("windows")
    ) {
      return true;
    }
  }
  return false;
}

function writeOctal(buf: Uint8Array, offset: number, length: number, value: number): void {
  const oct = Math.max(0, Math.floor(value)).toString(8);
  const padded = oct.padStart(length - 1, "0").slice(-(length - 1));
  for (let i = 0; i < padded.length; i++) {
    buf[offset + i] = padded.charCodeAt(i);
  }
  buf[offset + length - 1] = 0;
}

function writeAscii(buf: Uint8Array, offset: number, maxLen: number, text: string): void {
  const bytes = Buffer.from(text, "utf8");
  const n = Math.min(bytes.length, maxLen);
  buf.set(bytes.subarray(0, n), offset);
}

function makeTarHeader(
  name: string,
  size: number,
  mode: number,
  mtimeSec: number,
  typeFlag: "0" | "5" | "x",
): Uint8Array {
  const hdr = new Uint8Array(512);
  writeAscii(hdr, 0, 100, name);
  writeOctal(hdr, 100, 8, mode & 0o7777);
  writeOctal(hdr, 108, 8, 0);
  writeOctal(hdr, 116, 8, 0);
  writeOctal(hdr, 124, 12, size);
  writeOctal(hdr, 136, 12, mtimeSec);
  // Checksum field filled with ASCII spaces prior to summing.
  hdr.fill(0x20, 148, 156);
  hdr[156] = typeFlag.charCodeAt(0);
  writeAscii(hdr, 257, 6, "ustar\0");
  writeAscii(hdr, 263, 2, "00");
  writeAscii(hdr, 265, 32, "root");
  writeAscii(hdr, 297, 32, "root");
  writeOctal(hdr, 329, 8, 0);
  writeOctal(hdr, 337, 8, 0);

  let sum = 0;
  for (let i = 0; i < 512; i++) sum += hdr[i];
  const chk = sum.toString(8).padStart(6, "0");
  for (let i = 0; i < 6; i++) hdr[148 + i] = chk.charCodeAt(i);
  hdr[154] = 0;
  hdr[155] = 0x20;
  return hdr;
}

function makePaxRecord(key: string, value: string): Uint8Array {
  const suffix = ` ${key}=${value}\n`;
  const suffixBytes = Buffer.byteLength(suffix, "utf8");
  let len = suffixBytes + 2;
  while (true) {
    const total = String(len).length + suffixBytes;
    if (total === len) break;
    len = total;
  }
  return Buffer.from(`${len}${suffix}`, "utf8");
}

function padBlock(size: number): Uint8Array | null {
  const rem = size % 512;
  return rem === 0 ? null : new Uint8Array(512 - rem);
}

interface TarStats {
  files: number;
  dirs: number;
  bytes: number;
}

interface TarWriter {
  write(chunk: Uint8Array): void | number | Promise<number>;
}

function writeTarEntry(
  writer: TarWriter,
  relPosix: string,
  typeFlag: "0" | "5",
  mode: number,
  mtimeSec: number,
  data?: Uint8Array,
): void {
  const nameBytes = Buffer.from(relPosix, "utf8");
  const needsPax = nameBytes.length > 100 || nameBytes.some((b) => b >= 0x80);
  let headerName = relPosix;
  if (needsPax) {
    const paxData = makePaxRecord("path", relPosix);
    const paxName = `PaxHeaders.0/${path.posix.basename(relPosix)}`.slice(0, 99);
    writer.write(makeTarHeader(paxName, paxData.length, 0o644, mtimeSec, "x"));
    writer.write(paxData);
    const paxPad = padBlock(paxData.length);
    if (paxPad) writer.write(paxPad);
    headerName = relPosix.slice(0, 99);
  }
  const size = data ? data.length : 0;
  writer.write(makeTarHeader(headerName, size, mode, mtimeSec, typeFlag));
  if (data && data.length > 0) {
    writer.write(data);
    const dataPad = padBlock(data.length);
    if (dataPad) writer.write(dataPad);
  }
}

function streamFilteredDaemonTar(writer: TarWriter): TarStats {
  const stats: TarStats = { files: 0, dirs: 0, bytes: 0 };

  function walk(absDir: string, relDir: string): void {
    const entries = readdirSync(absDir, { withFileTypes: true }).sort((a, b) =>
      a.name.localeCompare(b.name),
    );
    for (const entry of entries) {
      const relPosix = relDir ? `${relDir}/${entry.name}` : entry.name;
      if (shouldExcludeRelPath(relPosix)) continue;
      const absPath = path.join(absDir, entry.name);
      const st = statSync(absPath);
      const mtimeSec = Math.floor(st.mtimeMs / 1000);
      if (entry.isDirectory()) {
        writeTarEntry(writer, `${relPosix}/`, "5", 0o755, mtimeSec);
        stats.dirs++;
        walk(absPath, relPosix);
      } else if (entry.isFile()) {
        const data = readFileSync(absPath);
        const mode =
          process.platform === "win32"
            ? entry.name.endsWith(".sh")
              ? 0o755
              : 0o644
            : (st.mode & 0o777) || 0o644;
        writeTarEntry(writer, relPosix, "0", mode, mtimeSec, data);
        stats.files++;
        stats.bytes += data.length;
      }
    }
  }

  walk(DAEMON_DIR, "");
  // End-of-archive marker: two 512-byte zero blocks.
  writer.write(new Uint8Array(1024));
  return stats;
}

function shellQuote(arg: string): string {
  return `'${arg.replace(/'/g, `'\\''`)}'`;
}

async function main(): Promise<void> {
  const opts = parseArgs(process.argv.slice(2));
  const startMs = performance.now();

  const quotedPkgs = opts.pkgs.map(shellQuote).join(" ");
  const quotedExtra = opts.extraTestArgs.map(shellQuote).join(" ");
  const extraPart = quotedExtra ? `${quotedExtra} ` : "";
  const extraDisplay = opts.extraTestArgs.length > 0 ? `${opts.extraTestArgs.join(" ")} ` : "";
  const containerScript = [
    "set -euo pipefail",
    't0=$(date +%s%3N)',
    "mkdir -p /tmp/d",
    "tar -xf - -C /tmp/d",
    "cd /tmp/d",
    't1=$(date +%s%3N)',
    'printf "==> [docker] synced into /tmp/d in %.2fs\\n" "$(awk "BEGIN {printf \\"%.2f\\", ($t1 - $t0) / 1000}")"',
    'printf "==> [docker] CGO_ENABLED=1 go vet %s\\n" ' + shellQuote(opts.pkgs.join(" ")),
    `CGO_ENABLED=1 go vet ${quotedPkgs}`,
    't2=$(date +%s%3N)',
    'printf "==> [docker] go vet passed in %.2fs\\n" "$(awk "BEGIN {printf \\"%.2f\\", ($t2 - $t1) / 1000}")"',
    `printf "==> [docker] CGO_ENABLED=1 go test -race -count=1 -timeout %s %s%s\\n" ${shellQuote(opts.timeout)} ${shellQuote(extraDisplay)} ${shellQuote(opts.pkgs.join(" "))}`,
    `CGO_ENABLED=1 go test -race -count=1 -timeout ${shellQuote(opts.timeout)} ${extraPart}${quotedPkgs}`,
    't3=$(date +%s%3N)',
    'printf "==> [docker] go test -race passed in %.2fs (vet %.2fs + test %.2fs, container total %.2fs)\\n" ' +
      '"$(awk "BEGIN {printf \\"%.2f\\", ($t3 - $t2) / 1000}")" ' +
      '"$(awk "BEGIN {printf \\"%.2f\\", ($t2 - $t1) / 1000}")" ' +
      '"$(awk "BEGIN {printf \\"%.2f\\", ($t3 - $t2) / 1000}")" ' +
      '"$(awk "BEGIN {printf \\"%.2f\\", ($t3 - $t0) / 1000}")"',
  ].join("\n");

  const dockerArgs = [
    "run",
    "--rm",
    "-i",
    "-v",
    `${VOLUME_MODCACHE}:/go/pkg/mod`,
    "-v",
    `${VOLUME_RACE_CACHE}:/root/.cache/go-build`,
    opts.image,
    "bash",
    "-c",
    containerScript,
  ];

  console.log(
    `==> Linux Docker -race runner (${opts.image}, pkgs=${opts.pkgs.join(" ")}, volumes=${VOLUME_MODCACHE},${VOLUME_RACE_CACHE})`,
  );

  const proc = Bun.spawn(["docker", ...dockerArgs], {
    stdin: "pipe",
    stdout: "inherit",
    stderr: "inherit",
  });

  const tarStartMs = performance.now();
  const tarStats = streamFilteredDaemonTar(proc.stdin);
  await proc.stdin.flush();
  proc.stdin.end();
  const tarElapsedSec = (performance.now() - tarStartMs) / 1000;
  console.log(
    `==> streamed ${tarStats.files} files (${(tarStats.bytes / (1024 * 1024)).toFixed(2)} MiB, ${tarStats.dirs} dirs) in ${tarElapsedSec.toFixed(2)}s`,
  );

  const exitCode = await proc.exited;
  const totalElapsedSec = (performance.now() - startMs) / 1000;
  if (exitCode !== 0) {
    console.error(`==> Docker -race FAILED (exit ${exitCode}) in ${totalElapsedSec.toFixed(2)}s`);
    process.exit(exitCode);
  }
  console.log(`==> Docker -race PASS (host wall: ${totalElapsedSec.toFixed(2)}s)`);
}

await main();
