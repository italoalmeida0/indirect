import { readdirSync, statSync, readFileSync, existsSync } from "fs";
import { join } from "path";

// Entry points / public module boundaries where exports are expected to be available
const IGNORED_EXPORT_FILES = new Set([
  "server/index.ts",
  "web/src/index.tsx",
  "web/src/boot.tsx",
]);

function getAllFiles(dir: string, ext = [".ts", ".tsx"]): string[] {
  if (!existsSync(dir)) return [];
  const files: string[] = [];
  for (const entry of readdirSync(dir)) {
    const full = join(dir, entry).replaceAll("\\", "/");
    if (
      entry === "node_modules" ||
      entry === "dist" ||
      entry === "data" ||
      entry === ".git" ||
      entry === "indirect-code-daemon" ||
      entry === "tmp"
    ) {
      continue;
    }
    const st = statSync(full);
    if (st.isDirectory()) {
      files.push(...getAllFiles(full, ext));
    } else if (ext.some((e) => full.endsWith(e))) {
      files.push(full);
    }
  }
  return files;
}

const prodFiles = [...getAllFiles("server"), ...getAllFiles("web/src")];
const testFiles = getAllFiles("test");
const allScriptFiles = getAllFiles("scripts");
// Operator/build/bench scripts legitimately invoke production helpers;
// `scripts/test-*.ts` are browser/e2e test suites and count as test-only callers.
const testScriptFiles = allScriptFiles.filter((f) => /(?:^|\/)test-[^/]+$/.test(f));
const prodScriptFiles = allScriptFiles.filter((f) => !/(?:^|\/)test-[^/]+$/.test(f));

interface ExportItem {
  file: string;
  name: string;
  kind: string;
  line: number;
  isTestHook: boolean;
}

// Regex to capture top-level named exports:
// export (async) function foo / export const foo / export let foo / export type foo / export interface foo / export class foo
const exportRegex = /^export\s+(?:async\s+)?(function|const|let|var|type|interface|class)\s+([A-Za-z0-9_$]+)/gm;

const allExports: ExportItem[] = [];
const prodContents: { file: string; content: string }[] = [];

for (const file of prodFiles) {
  const content = readFileSync(file, "utf8");
  prodContents.push({ file, content });
  if (IGNORED_EXPORT_FILES.has(file) || file.endsWith(".d.ts")) continue;
  const lines = content.split(/\r?\n/);
  let match;
  exportRegex.lastIndex = 0;
  while ((match = exportRegex.exec(content)) !== null) {
    const kind = match[1]!;
    const name = match[2]!;
    const line = content.slice(0, match.index).split("\n").length;
    // Allow explicit `@test-hook` annotation in the preceding docblock/comment
    // (within 6 lines above the export) for intentional test observability/reset hooks.
    const leadingContext = lines.slice(Math.max(0, line - 7), line).join("\n");
    const isTestHook = /@test-hook\b/.test(leadingContext);
    allExports.push({ file, name, kind, line, isTestHook });
  }
}

const prodScriptContents = prodScriptFiles.map((file) => ({ file, content: readFileSync(file, "utf8") }));
const testContents = [...testFiles, ...testScriptFiles].map((file) => ({ file, content: readFileSync(file, "utf8") }));

// Single-pass O(total bytes) identifier index matching JS `\bname\b` semantics.
// In JavaScript regexes `\w` is `[A-Za-z0-9_]`, so for every export name without
// `$`, maximal `[A-Za-z0-9_]+` tokens match `\b${name}\b` identically. Any rare
// `$`-containing name falls back to the exact regex so behavior stays 100% identical.
const WORD_RE = /[A-Za-z0-9_]+/g;
const indexedNames = new Set<string>();
for (const exp of allExports) {
  if (!exp.name.includes("$")) indexedNames.add(exp.name);
}

const prodTokenCounts = new Map<string, number>();
for (const { content } of prodContents) {
  WORD_RE.lastIndex = 0;
  let m: RegExpExecArray | null;
  while ((m = WORD_RE.exec(content)) !== null) {
    const tok = m[0];
    if (indexedNames.has(tok)) {
      prodTokenCounts.set(tok, (prodTokenCounts.get(tok) ?? 0) + 1);
    }
  }
}

// Only names with <= 1 occurrence across all production files (i.e. only their
// own declaration) need to be checked against operator scripts and tests.
const uncheckedNames = new Set<string>();
for (const name of indexedNames) {
  if ((prodTokenCounts.get(name) ?? 0) <= 1) uncheckedNames.add(name);
}

const prodScriptTokens = new Set<string>();
if (uncheckedNames.size > 0) {
  for (const { content } of prodScriptContents) {
    WORD_RE.lastIndex = 0;
    let m: RegExpExecArray | null;
    while ((m = WORD_RE.exec(content)) !== null) {
      const tok = m[0];
      if (uncheckedNames.has(tok)) {
        prodScriptTokens.add(tok);
        uncheckedNames.delete(tok);
        if (uncheckedNames.size === 0) break;
      }
    }
    if (uncheckedNames.size === 0) break;
  }
}

const testTokens = new Set<string>();
if (uncheckedNames.size > 0) {
  for (const { content } of testContents) {
    WORD_RE.lastIndex = 0;
    let m: RegExpExecArray | null;
    while ((m = WORD_RE.exec(content)) !== null) {
      const tok = m[0];
      if (uncheckedNames.has(tok)) {
        testTokens.add(tok);
        uncheckedNames.delete(tok);
        if (uncheckedNames.size === 0) break;
      }
    }
    if (uncheckedNames.size === 0) break;
  }
}

const deadExports: ExportItem[] = [];
const testOnlyDeadExports: ExportItem[] = [];

for (const exp of allExports) {
  if (!exp.name.includes("$")) {
    // 1 occurrence in prodFiles is the declaration itself; any count > 1 means
    // another local prod reference or cross-file prod reference exists.
    if ((prodTokenCounts.get(exp.name) ?? 0) > 1 || prodScriptTokens.has(exp.name)) continue;
    if (!testTokens.has(exp.name)) {
      deadExports.push(exp);
    } else if (!exp.isTestHook) {
      testOnlyDeadExports.push(exp);
    }
    continue;
  }

  // Exact fallback for rare `$`-containing export names.
  const wordRegex = new RegExp(`\\b${exp.name}\\b`, "g");
  let prodUses = 0;

  for (const { file, content } of prodContents) {
    const count = (content.match(wordRegex) || []).length;
    if (file === exp.file) {
      if (count > 1) prodUses += count - 1;
    } else {
      prodUses += count;
    }
    if (prodUses > 0) break;
  }

  if (prodUses === 0) {
    for (const { content } of prodScriptContents) {
      wordRegex.lastIndex = 0;
      if (wordRegex.test(content)) {
        prodUses++;
        break;
      }
    }
  }

  if (prodUses > 0) continue;

  let testUses = 0;
  for (const { content } of testContents) {
    wordRegex.lastIndex = 0;
    if (wordRegex.test(content)) {
      testUses++;
      break;
    }
  }

  if (testUses === 0) {
    deadExports.push(exp);
  } else if (!exp.isTestHook) {
    testOnlyDeadExports.push(exp);
  }
}

let failed = false;
if (deadExports.length > 0) {
  failed = true;
  console.error(`\n❌ Found ${deadExports.length} dead export(s) with zero usages in the repository:`);
  for (const d of deadExports) {
    console.error(`  - ${d.file}:${d.line} (${d.kind} ${d.name})`);
  }
}

if (testOnlyDeadExports.length > 0) {
  failed = true;
  console.error(
    `\n❌ Found ${testOnlyDeadExports.length} test-only dead export(s) (referenced only by tests, never by production code):`,
  );
  for (const d of testOnlyDeadExports) {
    console.error(`  - ${d.file}:${d.line} (${d.kind} ${d.name})`);
  }
  console.error("  Remove dead production code (migrate tests to the live code), or tag intentional hooks with @test-hook.");
}

if (failed) {
  console.error("\nPlease clean up dead exports before committing.\n");
  process.exit(1);
} else {
  console.log(`✓ No dead or unmarked test-only exports found across ${allExports.length} production exports.`);
}
