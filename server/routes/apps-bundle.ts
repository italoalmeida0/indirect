/**
 * Personal Apps multi-file frontend bundler, AST security auditor, and
 * Obscura interactive lint runner (server side).
 *
 * Pipeline:
 *   1. Validate paths (no traversal / absolute paths), file count (<= 64),
 *      and total size (<= 2 MB).
 *   2. Separate `.css` files (sanitized against `@import`, `expression(`,
 *      `javascript:`, `</style`) from `.ts/.tsx/.js/.jsx` (+ `.json`) modules.
 *   3. Compile every JS/TS/TSX module individually with Sucrase (line-preserving
 *      + source maps) and audit with `sanitizeModelModule(..., { allowAppKit: true,
 *      allowRelativeSpecifiers })` so ALL sandbox-escape neutralizations stay 100%
 *      active on EVERY file. Any compile error, invalid import, or stripped
 *      forbidden capability fails closed with exact `{ file, line, column }`
 *      and a `createCodeFrame` snippet of the original source.
 *   4. Rewrite relative imports in-place (MagicString, zero line shift) to
 *      canonical virtual module specifiers (`indirect-app-mod/<idx>.js`) and
 *      strip side-effect CSS imports in-place. Chained source maps preserve
 *      original file/line mapping all the way through runtime stack traces.
 *   5. Run Obscura headless browser lint over the multi-module graph with a
 *      lightweight mock `__app` RPC bridge so apps using `useAppQuery` /
 *      `useAppStream` mount and render cleanly.
 */
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { parse } from "acorn";
import * as walk from "acorn-walk";
import MagicString from "magic-string";
import { transform } from "sucrase";
import remapping from "@jridgewell/remapping";

import {
  auditCanvasCssVars,
  escapeScriptClose,
  sanitizeModelModule,
} from "../../web/src/indirect-code/components/generative-ui/model-code";
import {
  appendGlobalImports,
  globalImportsFor,
} from "../../web/src/indirect-code/components/generative-ui/jsx-compile";
import {
  SourceMapIndex,
  type SourcePosition,
} from "../../web/src/indirect-code/components/generative-ui/lint-compile";
import { createCodeFrame } from "../../web/src/indirect-code/components/generative-ui/code-frame";
import {
  buildJsxImportMap,
  buildReactShimModule,
  buildRuntimeScript,
  escapeStyleClose,
  WIDGET_BASE_CSS,
} from "../../web/src/indirect-code/components/generative-ui/widget-doc";
import { buildKitModule, KIT_MODULE_SPECIFIER } from "../../web/src/indirect-code/components/generative-ui/kit";
import {
  APP_KIT_CSS,
  APP_KIT_MODULE_SPECIFIER,
  buildAppKitModule,
} from "../../web/src/indirect-code/components/generative-ui/app-kit";
import { REACT_RUNTIME_JS } from "../../web/src/indirect-code/components/generative-ui/react-runtime";
import { WEBGL_POLYFILL_JS } from "../../web/src/indirect-code/components/generative-ui/webgl-polyfill";
import { SVG_METRICS_POLYFILL_JS } from "../../web/src/indirect-code/components/generative-ui/svg-metrics-polyfill";
import { BROWSER_SHIMS_JS } from "../../web/src/indirect-code/components/generative-ui/browser-shims";
import { ensureObscuraBrowser } from "./obscura";
import { APP_ONLY_LIB_FILES, readVendorFile, referencedLibModules } from "./gen-ui-libs";
import { LINT_PAGE_CSP, WidgetLintBusyError } from "./widget-lint";

type AnyNode = any;

export const MAX_APP_FILES = 64;
export const MAX_APP_TOTAL_BYTES = 2 * 1024 * 1024;
const DEFAULT_ENTRY = "frontend/App.tsx";
const SCRIPT_EXT_RE = /\.(?:tsx|ts|jsx|js)$/i;
const CSS_EXT_RE = /\.css$/i;
const JSON_EXT_RE = /\.json$/i;
const RELATIVE_RESOLVE_EXTS = [
  "",
  ".tsx",
  ".ts",
  ".jsx",
  ".js",
  ".json",
  ".css",
  "/index.tsx",
  "/index.ts",
  "/index.jsx",
  "/index.js",
];

export interface AppLintError {
  file?: string;
  phase: "compile" | "audit" | "render" | "test";
  message: string;
  line?: number;
  column?: number;
}

export interface BundledAppModule {
  /** Normalized POSIX path inside the app bundle (e.g. `"frontend/App.tsx"`). */
  path: string;
  /** Bare importmap specifier (e.g. `"indirect-app-mod/0.js"`). */
  virtualSpec: string;
  /** Filename inside the Obscura temp `app/` dir (e.g. `"m0.js"`). */
  virtualFile: string;
  /** Final sanitized, import-rewritten ESM source (entry includes auto-mount glue). */
  code: string;
  /** Original authored file source (for code frames). */
  originalSource: string;
  /** Compiled -> original source map index. */
  map: SourceMapIndex | null;
}

export type AppBundleResult =
  | {
      ok: true;
      entry: string;
      entrySpec: string;
      modules: BundledAppModule[];
      appCss: string;
      warnings: string[];
    }
  | {
      ok: false;
      errors: AppLintError[];
      warnings: string[];
    };

export interface BundleAppFrontendInput {
  entry?: string;
  files: Record<string, string>;
}

export interface AppFrontendLintViewport {
  width?: number;
  height?: number;
}

export interface AppFrontendLintRequest {
  appId?: string;
  entry?: string;
  files: Record<string, string>;
  test?: string;
  mockRpc?: Record<string, unknown>;
  meta?: Record<string, unknown>;
  screenshot?: boolean;
  theme?: "dark" | "light";
  viewport?: AppFrontendLintViewport;
  signal?: AbortSignal;
}

export interface AppFrontendLintResult {
  ok: boolean;
  errors: AppLintError[];
  warnings?: string[];
  notes?: string[];
  output: string;
  durationMs: number;
  screenshotBase64?: string;
  screenshotWidth?: number;
  screenshotHeight?: number;
  theme?: "dark" | "light";
}

/** Escape JSON safely for embedding inside an inline `<script>` tag. */
export function serializeSafeScriptJson(value: unknown): string {
  return escapeScriptClose(
    JSON.stringify(value)
      .replace(/</g, "\\u003c")
      .replace(/>/g, "\\u003e")
      .replace(/\u2028/g, "\\u2028")
      .replace(/\u2029/g, "\\u2029"),
  );
}

function withFrame(message: string, source: string, pos?: SourcePosition): string {
  if (!pos?.line || !source) return message;
  return `${message}\n${createCodeFrame(source, {
    line: pos.line,
    column: pos.column >= 0 ? pos.column + 1 : undefined,
  })}`;
}

const APP_FILE_PATH_RE = /^[A-Za-z0-9._/-]+$/;
const SAFE_CSS_DATA_IMAGE_RE =
  /^data:image\/(?:png|jpeg|jpg|gif|webp|avif|bmp|x-icon|vnd\.microsoft\.icon);base64,[A-Za-z0-9+/=\s]+$/i;
const SAFE_CSS_FRAGMENT_RE = /^#[A-Za-z_][A-Za-z0-9_.:-]*$/;

/**
 * Validate and canonicalize an app bundle file path.
 * Blocks absolute paths, Windows drives, backslashes, NUL bytes, `..` traversal,
 * and characters outside the strict `[A-Za-z0-9._/-]` allowlist.
 */
function normalizeAppFilePath(raw: string): string | null {
  if (typeof raw !== "string") return null;
  let cleaned = raw.trim();
  if (!cleaned || cleaned.length > 512) return null;
  if (cleaned.includes("\0") || cleaned.includes("\\")) return null;
  if (cleaned.startsWith("/") || /^[a-zA-Z]:/.test(cleaned)) return null;
  while (cleaned.startsWith("./")) cleaned = cleaned.slice(2);
  if (!cleaned || cleaned.startsWith("/")) return null;
  if (!APP_FILE_PATH_RE.test(cleaned)) return null;
  if (cleaned.includes("/*") || cleaned.includes("*/")) return null;
  const parts = cleaned.split("/");
  const out: string[] = [];
  for (const part of parts) {
    if (!part || part === "." || part === "..") return null;
    out.push(part);
  }
  return out.length > 0 ? out.join("/") : null;
}

function sanitizeCssCommentLabel(raw: string): string {
  return raw.replace(/[^A-Za-z0-9._/-]/g, "_").replace(/\/\*|\*\//g, "_");
}

/** Resolve a relative specifier from `fromFile` to an existing canonical key in `knownPaths`. */
function resolveRelativeTarget(
  spec: string,
  fromFile: string,
  knownPaths: Set<string>,
): string | null {
  if (!spec.startsWith("./") && !spec.startsWith("../")) return null;
  if (spec.includes("\\") || spec.includes("\0")) return null;
  const baseParts = fromFile.split("/").slice(0, -1);
  const stack = [...baseParts];
  for (const part of spec.split("/")) {
    if (!part || part === ".") continue;
    if (part === "..") {
      if (stack.length === 0) return null;
      stack.pop();
    } else {
      stack.push(part);
    }
  }
  const base = stack.join("/");
  if (!base) return null;
  for (const ext of RELATIVE_RESOLVE_EXTS) {
    const candidate = base + ext;
    if (knownPaths.has(candidate)) return candidate;
  }
  return null;
}

function decodeCssCodePoint(hex: string): string {
  const cp = Number.parseInt(hex, 16);
  if (!Number.isFinite(cp) || cp === 0 || cp > 0x10ffff || (cp >= 0xd800 && cp <= 0xdfff)) {
    return "\uFFFD";
  }
  return String.fromCodePoint(cp);
}

/** Decode all CSS backslash escapes (hex escapes, escaped line continuations, escaped chars). */
function decodeCssEscapes(raw: string): string {
  return raw
    .replace(/\\(?:\r\n|[\r\n\f])/g, "")
    .replace(/\\([0-9a-fA-F]{1,6})[ \t\r\n\f]?/g, (_m, hex: string) => decodeCssCodePoint(hex))
    .replace(/\\([^\r\n\f0-9a-fA-F])/g, "$1");
}

/**
 * Decode CSS backslash escapes outside quoted strings so obfuscated directives
 * (`@\69mport`, `\75rl(`, `exp\72ession(`, `-moz-b\69nding:`, `behav\69or:`)
 * become plain tokens before directive filtering while leaving string escapes
 * and escaped selector punctuation (e.g. `.sm\:flex`) intact.
 */
function decodeCssOutsideStrings(css: string): string {
  let out = "";
  let quote: '"' | "'" | null = null;
  let i = 0;
  const hexRe = /\\([0-9a-fA-F]{1,6})[ \t\r\n\f]?/y;
  while (i < css.length) {
    const ch = css[i]!;
    if (quote !== null) {
      if (ch === "\\" && i + 1 < css.length) {
        if (css[i + 1] === "\r" && css[i + 2] === "\n") {
          out += "\\\r\n";
          i += 3;
        } else {
          out += ch + css[i + 1]!;
          i += 2;
        }
        continue;
      }
      if (ch === quote || ch === "\n" || ch === "\r" || ch === "\f") quote = null;
      out += ch;
      i++;
      continue;
    }
    if (ch === '"' || ch === "'") {
      quote = ch;
      out += ch;
      i++;
      continue;
    }
    if (ch === "\\" && i + 1 < css.length) {
      hexRe.lastIndex = i;
      const hexMatch = hexRe.exec(css);
      if (hexMatch) {
        out += decodeCssCodePoint(hexMatch[1]!);
        i = hexRe.lastIndex;
        continue;
      }
      const next = css[i + 1]!;
      if (/[A-Za-z@-]/.test(next)) {
        out += next;
        i += 2;
        continue;
      }
      out += ch + next;
      i += 2;
      continue;
    }
    out += ch;
    i++;
  }
  return out;
}

/**
 * Sanitize model-authored app CSS against external stylesheet/image/font loads,
 * comment/escape obfuscation, script URLs, legacy CSS expression sinks, and `</style>` breakout.
 */
export function sanitizeAppCss(raw: string): string {
  if (!raw) return "";
  let out = raw;
  // 1. Strip ALL CSS comments FIRST (including unclosed trailing comments) so
  //    split tokens like `exp/**/ression(` or `@/**/import` collapse before scanning.
  while (out.includes("/*")) {
    out = out.replace(/\/\*[\s\S]*?(?:\*\/|$)/g, "");
  }
  // 2. Decode CSS backslash escapes outside strings (`@\69mport`, `\75rl(`, `exp\72ession(`).
  out = decodeCssOutsideStrings(out);
  // 3. Strip multiline @import rules (terminated by `;` outside quotes or EOF).
  out = out.replace(
    /@import\b(?:(?:"(?:\\[\s\S]|[^"\\])*"|'(?:\\[\s\S]|[^'\\])*'|[^;])*)(?:;|$)/gi,
    "/* blocked import */",
  );
  // 4. Neutralize ANY url(...) whose decoded target is not a safe non-SVG raster data:image/ URL
  //    or an internal `#fragment` SVG reference (also handles malformed/unclosed `url(`).
  out = out.replace(
    /\burl\s*\(\s*(?:(?:"((?:\\[\s\S]|[^"\\])*)"|'((?:\\[\s\S]|[^'\\])*)'|([^)]*))\s*\)|[^;]*(?:;|$))/gi,
    (match, dq: string | undefined, sq: string | undefined, bare: string | undefined) => {
      if (dq === undefined && sq === undefined && bare === undefined) {
        return match.endsWith(";") ? "/* blocked url */ none;" : "/* blocked url */ none";
      }
      const rawTarget = dq ?? sq ?? bare ?? "";
      const decoded = decodeCssEscapes(rawTarget).trim();
      if (SAFE_CSS_FRAGMENT_RE.test(decoded)) {
        return `url(${decoded})`;
      }
      if (SAFE_CSS_DATA_IMAGE_RE.test(decoded)) {
        return `url("${decoded.replace(/\s+/g, "")}")`;
      }
      return "/* blocked url */ none";
    },
  );
  // Block `image-set(...)` / `-webkit-image-set(...)` which can fetch bare string URLs without `url(...)`.
  out = out.replace(/(?:-webkit-)?image-set\s*\(/gi, "/* blocked image-set */ blocked-image-set(");
  // 5. Neutralize legacy CSS script sinks and scriptable URL schemes.
  out = out.replace(/expression\s*\(/gi, "/* blocked expression */(");
  out = out.replace(/javascript\s*:/gi, "blocked:");
  out = out.replace(/vbscript\s*:/gi, "blocked:");
  out = out.replace(/data\s*:\s*text\/html/gi, "blocked:text/html");
  out = out.replace(/-moz-binding\s*:/gi, "/* blocked */ --blocked-binding:");
  out = out.replace(/\bbehavior\s*:/gi, "/* blocked */ --blocked-behavior:");
  return escapeScriptClose(escapeStyleClose(out));
}

/**
 * Append line-preserving auto-mount glue to the Personal App entry module.
 * Mounts into `#app-root` (falling back to `document.body`).
 */
function appendAppEntryMount(sanitizedCode: string): string {
  let code = sanitizedCode;
  let defaultRef = "App";
  let ast: AnyNode | null;
  try {
    ast = parse(sanitizedCode, { ecmaVersion: "latest", sourceType: "module" });
  } catch {
    ast = null;
  }
  if (ast) {
    const body: AnyNode[] = ast.body || [];
    const def = body.find((n) => n.type === "ExportDefaultDeclaration");
    if (def) {
      const decl = def.declaration;
      if (decl?.type === "Identifier" && decl.name) {
        defaultRef = decl.name;
      } else if (
        (decl?.type === "FunctionDeclaration" || decl?.type === "ClassDeclaration") &&
        decl.id?.name
      ) {
        defaultRef = decl.id.name;
      } else if (decl && typeof def.start === "number" && typeof decl.start === "number") {
        const ms = new MagicString(sanitizedCode);
        const prefix = sanitizedCode.slice(def.start, decl.start);
        const kwMatch = /^export(?:[\s\uFEFF\xA0]|\/\/[^\r\n]*(?:\r?\n|$)|\/\*[\s\S]*?\*\/)+default\b/.exec(prefix);
        const kwEnd = kwMatch ? def.start + kwMatch[0].length : decl.start;
        const replaced = sanitizedCode.slice(def.start, kwEnd);
        const nl = (replaced.match(/\n/g) || []).length;
        const spacer = kwEnd === decl.start ? " " : "";
        ms.overwrite(def.start, kwEnd, "const __appDefaultExport =" + "\n".repeat(nl) + spacer);
        if (typeof def.end === "number" && sanitizedCode[def.end - 1] !== ";") {
          ms.appendRight(def.end, ";");
        }
        code = ms.toString() + "\nexport default __appDefaultExport;";
        defaultRef = "__appDefaultExport";
      }
    } else {
      for (const n of body) {
        if (n.type !== "ExportNamedDeclaration" || !Array.isArray(n.specifiers)) continue;
        const spec = n.specifiers.find(
          (s: AnyNode) =>
            s?.type === "ExportSpecifier" &&
            (s.exported?.name === "default" || s.exported?.value === "default"),
        );
        if (!spec) continue;
        if (!n.source && spec.local?.name) {
          defaultRef = spec.local.name;
          break;
        }
        if (n.source && typeof n.source.value === "string") {
          const importedName: string | undefined = spec.local?.name ?? spec.local?.value;
          if (importedName) {
            const importStmt =
              importedName === "default"
                ? `import __appDefaultExport from ${JSON.stringify(n.source.value)};`
                : /^[A-Za-z_$][A-Za-z0-9_$]*$/.test(importedName)
                  ? `import { ${importedName} as __appDefaultExport } from ${JSON.stringify(n.source.value)};`
                  : `import { ${JSON.stringify(importedName)} as __appDefaultExport } from ${JSON.stringify(n.source.value)};`;
            code = `${code}\n${importStmt}`;
            defaultRef = "__appDefaultExport";
            break;
          }
        }
      }
    }
  }
  const fallbackAppCheck =
    defaultRef !== "App"
      ? `if (!__appComp) { try { __appComp = App; } catch (err) { __appComp = null; } }\n  `
      : "";
  return `${code}
;
(function () {
  "use strict";
  var __appComp = null;
  try {
    __appComp = ${defaultRef};
  } catch (err) { __appComp = null; }
  ${fallbackAppCheck}try {
    if (!__appComp && typeof window.App === "function") __appComp = window.App;
    if (!__appComp) {
      if (window.__gu && window.__gu.reportError) window.__gu.reportError(new Error("app: export a default React component (e.g. export default function App)"));
      return;
    }
    var mountEl = document.getElementById("app-root") || document.body;
    var root = window.ReactDOMClient.createRoot(mountEl);
    root.render(window.React.createElement(__appComp, (window.__gu && window.__gu.state) || {}));
    if (window.__gu && window.__gu.onDestroy) window.__gu.onDestroy(function () { root.unmount(); });
  } catch (err) {
    try { if (window.__gu && window.__gu.reportError) window.__gu.reportError(err); else if (window.__gu) window.__gu.error = String(err); } catch {}
  }
})();
`;
}

/**
 * Compile, audit, and rewrite a multi-file Personal App frontend bundle.
 */
export function bundleAppFrontend(input: BundleAppFrontendInput): AppBundleResult {
  const errors: AppLintError[] = [];
  const warnings: string[] = [];

  if (!input || !input.files || typeof input.files !== "object" || Array.isArray(input.files)) {
    return {
      ok: false,
      errors: [{ phase: "compile", message: "files must be a non-empty map of file paths to source strings" }],
      warnings,
    };
  }

  const rawEntries = Object.entries(input.files);
  if (rawEntries.length === 0) {
    return {
      ok: false,
      errors: [{ phase: "compile", message: "app bundle has no files" }],
      warnings,
    };
  }
  if (rawEntries.length > MAX_APP_FILES) {
    return {
      ok: false,
      errors: [{ phase: "compile", message: `app bundle exceeds maximum of ${MAX_APP_FILES} files (got ${rawEntries.length})` }],
      warnings,
    };
  }

  const rawEntry = typeof input.entry === "string" && input.entry.trim() ? input.entry : DEFAULT_ENTRY;
  const normalizedEntry = normalizeAppFilePath(rawEntry);
  if (!normalizedEntry) {
    return {
      ok: false,
      errors: [{ file: rawEntry, phase: "compile", message: `invalid entry path: ${JSON.stringify(rawEntry)}` }],
      warnings,
    };
  }

  const normalizedFiles = new Map<string, string>();
  let totalBytes = 0;
  for (const [rawKey, content] of rawEntries) {
    const norm = normalizeAppFilePath(rawKey);
    if (!norm) {
      errors.push({
        file: rawKey,
        phase: "compile",
        message: `invalid file path (path traversal or absolute paths are forbidden): ${JSON.stringify(rawKey)}`,
      });
      continue;
    }
    if (typeof content !== "string") {
      errors.push({ file: norm, phase: "compile", message: "file content must be a string" });
      continue;
    }
    if (normalizedFiles.has(norm)) {
      errors.push({ file: norm, phase: "compile", message: `duplicate normalized file path: ${norm}` });
      continue;
    }
    totalBytes += Buffer.byteLength(content, "utf8");
    if (totalBytes > MAX_APP_TOTAL_BYTES) {
      return {
        ok: false,
        errors: [
          {
            file: norm,
            phase: "compile",
            message: `app bundle exceeds ${MAX_APP_TOTAL_BYTES} byte limit`,
          },
        ],
        warnings,
      };
    }
    normalizedFiles.set(norm, content);
  }

  if (errors.length > 0) {
    return { ok: false, errors, warnings };
  }

  let resolvedEntry = normalizedEntry;
  if (!normalizedFiles.has(resolvedEntry)) {
    if (!resolvedEntry.startsWith("frontend/") && normalizedFiles.has(`frontend/${resolvedEntry}`)) {
      resolvedEntry = `frontend/${resolvedEntry}`;
    } else if (
      resolvedEntry.startsWith("frontend/") &&
      normalizedFiles.has(resolvedEntry.slice("frontend/".length))
    ) {
      resolvedEntry = resolvedEntry.slice("frontend/".length);
    } else {
      return {
        ok: false,
        errors: [{ file: normalizedEntry, phase: "compile", message: `entry file not found in bundle: ${normalizedEntry}` }],
        warnings,
      };
    }
  }
  if (!SCRIPT_EXT_RE.test(resolvedEntry)) {
    return {
      ok: false,
      errors: [{ file: resolvedEntry, phase: "compile", message: `entry file must be a .ts/.tsx/.js/.jsx module: ${resolvedEntry}` }],
      warnings,
    };
  }

  const scriptPaths: string[] = [resolvedEntry];
  const cssPaths: string[] = [];
  const jsonPaths: string[] = [];
  const otherPaths = Array.from(normalizedFiles.keys())
    .filter((p) => p !== resolvedEntry)
    .sort();
  for (const p of otherPaths) {
    if (SCRIPT_EXT_RE.test(p)) scriptPaths.push(p);
    else if (CSS_EXT_RE.test(p)) cssPaths.push(p);
    else if (JSON_EXT_RE.test(p)) jsonPaths.push(p);
  }

  const modulePaths = [...scriptPaths, ...jsonPaths];
  const knownPaths = new Set<string>([...modulePaths, ...cssPaths]);
  const specByPath = new Map<string, { virtualSpec: string; virtualFile: string }>();
  modulePaths.forEach((p, idx) => {
    specByPath.set(p, {
      virtualSpec: `indirect-app-mod/${idx}.js`,
      virtualFile: `m${idx}.js`,
    });
  });

  const orderedCssImports: string[] = [];
  const bundledModules: BundledAppModule[] = [];

  for (let idx = 0; idx < modulePaths.length; idx++) {
    const modPath = modulePaths[idx]!;
    const originalSource = normalizedFiles.get(modPath)!;
    const { virtualSpec, virtualFile } = specByPath.get(modPath)!;

    if (JSON_EXT_RE.test(modPath)) {
      try {
        const parsed = JSON.parse(originalSource);
        bundledModules.push({
          path: modPath,
          virtualSpec,
          virtualFile,
          code: `export default ${escapeScriptClose(JSON.stringify(parsed))};\n`,
          originalSource,
          map: null,
        });
      } catch (e) {
        errors.push({
          file: modPath,
          phase: "compile",
          message: `invalid JSON in ${modPath}: ${e instanceof Error ? e.message : String(e)}`,
        });
      }
      continue;
    }

    // Stage 1: Sucrase TypeScript + JSX transform (line-preserving with source map)
    let sucraseCode: string;
    let sucraseMap: object;
    try {
      const out = transform(originalSource, {
        transforms: /\.(?:tsx|jsx)$/i.test(modPath) ? ["typescript", "jsx"] : ["typescript"],
        disableESTransforms: true,
        jsxPragma: "React.createElement",
        jsxFragmentPragma: "React.Fragment",
        production: true,
        filePath: modPath,
        sourceMapOptions: { compiledFilename: virtualFile },
      });
      sucraseCode = out.code;
      sucraseMap = out.sourceMap as unknown as object;
    } catch (err) {
      const loc = (err as { loc?: { line?: number; column?: number } }).loc;
      const msg = err instanceof Error ? err.message.replace(/^Error transforming [^:]+: /, "") : String(err);
      const pos = typeof loc?.line === "number" ? { line: loc.line, column: loc.column ?? 0 } : undefined;
      errors.push({
        file: modPath,
        phase: "compile",
        line: pos?.line,
        column: pos?.column,
        message: withFrame(`${modPath}: ${msg}`, originalSource, pos),
      });
      continue;
    }

    const sucraseMappings = (sucraseMap as { mappings?: string | number[][][] }).mappings;
    const sucraseIndex = sucraseMappings ? new SourceMapIndex(sucraseMappings) : null;

    // Stage 2: AST import + capability audit & sanitization (strict parity with widgets + opt-in app-kit & local relative files)
    const sanitized = sanitizeModelModule(sucraseCode, {
      allowAppKit: true,
      allowEsmSh: false,
      allowRelativeSpecifiers: knownPaths,
      currentFile: modPath,
    });
    if (!sanitized.ok) {
      const rawLoc = sanitized.errorLoc;
      let pos: SourcePosition | undefined;
      if (rawLoc?.line) {
        pos = sucraseIndex?.originalPositionFor(rawLoc.line, rawLoc.column ?? 0) ?? {
          line: rawLoc.line,
          column: rawLoc.column ?? 0,
        };
      }
      errors.push({
        file: modPath,
        phase: "audit",
        line: pos?.line,
        column: pos?.column,
        message: withFrame(`${modPath}: ${sanitized.error}`, originalSource, pos),
      });
      continue;
    }

    const postSanitizeChain = remapping([sanitized.map as never, sucraseMap as never], () => null);
    const postSanitizeIndex = new SourceMapIndex(postSanitizeChain.mappings as string | number[][][]);

    // Reject any forbidden capability stripped by the AST sandbox boundary (eval, fetch, constructor, etc.)
    if (sanitized.stripped.length > 0) {
      for (const finding of sanitized.stripped) {
        const orig = finding.line
          ? postSanitizeIndex.originalPositionFor(finding.line, finding.column ?? 0) ?? {
              line: finding.line,
              column: finding.column ?? 0,
            }
          : undefined;
        errors.push({
          file: modPath,
          phase: "audit",
          line: orig?.line,
          column: orig?.column,
          message: withFrame(`${modPath}: ${finding.reason} — forbidden in Personal Apps`, originalSource, orig),
        });
      }
      continue;
    }

    // Stage 3: Rewrite local relative imports in-place to virtual module specifiers (strip side-effect CSS imports)
    let rewriteAst: AnyNode;
    try {
      rewriteAst = parse(sanitized.code, {
        ecmaVersion: "latest",
        sourceType: "module",
        locations: true,
      });
    } catch {
      errors.push({
        file: modPath,
        phase: "audit",
        message: `${modPath}: sanitized module could not be re-parsed`,
      });
      continue;
    }

    const ms = new MagicString(sanitized.code);
    let modHadRewriteError = false;

    const mapNodePos = (node: AnyNode): SourcePosition | undefined => {
      const line: number | undefined = node?.loc?.start?.line;
      const column: number | undefined = node?.loc?.start?.column;
      if (typeof line !== "number") return undefined;
      return postSanitizeIndex.originalPositionFor(line, column ?? 0) ?? { line, column: column ?? 0 };
    };

    const rewriteSourceNode = (srcNode: AnyNode, enclosingImportDecl?: AnyNode) => {
      if (!srcNode || srcNode.type !== "Literal" || typeof srcNode.value !== "string") return;
      const spec = srcNode.value;
      if (!spec.startsWith("./") && !spec.startsWith("../")) return;

      const resolved = resolveRelativeTarget(spec, modPath, knownPaths);
      if (!resolved) {
        modHadRewriteError = true;
        const pos = mapNodePos(srcNode);
        errors.push({
          file: modPath,
          phase: "audit",
          line: pos?.line,
          column: pos?.column,
          message: withFrame(`${modPath}: unresolved relative import ${JSON.stringify(spec)}`, originalSource, pos),
        });
        return;
      }

      if (CSS_EXT_RE.test(resolved)) {
        if (enclosingImportDecl && (!enclosingImportDecl.specifiers || enclosingImportDecl.specifiers.length === 0)) {
          const span = sanitized.code.slice(enclosingImportDecl.start, enclosingImportDecl.end);
          const nl = (span.match(/\n/g) || []).length;
          ms.overwrite(enclosingImportDecl.start, enclosingImportDecl.end, "\n".repeat(nl));
          if (!orderedCssImports.includes(resolved)) orderedCssImports.push(resolved);
          return;
        }
        modHadRewriteError = true;
        const pos = mapNodePos(srcNode);
        errors.push({
          file: modPath,
          phase: "audit",
          line: pos?.line,
          column: pos?.column,
          message: withFrame(
            `${modPath}: CSS files support side-effect imports only (use \`import ${JSON.stringify(spec)}\`)`,
            originalSource,
            pos,
          ),
        });
        return;
      }

      const targetInfo = specByPath.get(resolved);
      if (!targetInfo) {
        modHadRewriteError = true;
        const pos = mapNodePos(srcNode);
        errors.push({
          file: modPath,
          phase: "audit",
          line: pos?.line,
          column: pos?.column,
          message: withFrame(`${modPath}: unsupported imported file type ${JSON.stringify(resolved)}`, originalSource, pos),
        });
        return;
      }
      ms.overwrite(srcNode.start, srcNode.end, JSON.stringify(targetInfo.virtualSpec));
    };

    walk.simple(rewriteAst, {
      ImportDeclaration(node: AnyNode) {
        rewriteSourceNode(node.source, node);
      },
      ExportNamedDeclaration(node: AnyNode) {
        if (node.source) rewriteSourceNode(node.source);
      },
      ExportAllDeclaration(node: AnyNode) {
        rewriteSourceNode(node.source);
      },
      ImportExpression(node: AnyNode) {
        rewriteSourceNode(node.source);
      },
    });

    if (modHadRewriteError) continue;

    const rewrittenCode = ms.toString();
    const rewriteMap = ms.generateMap({ source: virtualFile, includeContent: false, hires: true }) as unknown as object;
    const finalChain = remapping(
      [rewriteMap as never, sanitized.map as never, sucraseMap as never],
      () => null,
    );
    const finalIndex = new SourceMapIndex(finalChain.mappings as string | number[][][]);

    const withGlobals = escapeScriptClose(appendGlobalImports(rewrittenCode, globalImportsFor(originalSource)));
    const finalCode = idx === 0 ? appendAppEntryMount(withGlobals) : withGlobals;

    bundledModules.push({
      path: modPath,
      virtualSpec,
      virtualFile,
      code: finalCode,
      originalSource,
      map: finalIndex,
    });
  }

  if (errors.length > 0) {
    return { ok: false, errors, warnings };
  }

  const allCssOrder = [
    ...orderedCssImports,
    ...cssPaths.filter((p) => !orderedCssImports.includes(p)),
  ];
  const appCss = allCssOrder
    .map((p) => `/* ${sanitizeCssCommentLabel(p)} */\n${sanitizeAppCss(normalizedFiles.get(p) ?? "")}`)
    .join("\n\n");

  return {
    ok: true,
    entry: resolvedEntry,
    entrySpec: "indirect-app-mod/0.js",
    modules: bundledModules,
    appCss,
    warnings,
  };
}

/* ---------------- Obscura concurrency limiter ---------------- */

const LINT_TIMEOUT_S = 30;
const TEST_TIMEOUT_S = 12;
const DEFAULT_MAX_CONCURRENT_OBSCURA = 2;
const DEFAULT_MAX_OBSCURA_QUEUE = 8;
const MAX_OBSCURA_ATTEMPTS = 20;
const OBSCURA_RETRY_DELAY_MS = 150;

function maxConcurrentObscura(): number {
  const raw = Number.parseInt(process.env.GEN_UI_LINT_CONCURRENCY ?? "", 10);
  return Number.isFinite(raw) && raw >= 1 ? Math.min(8, raw) : DEFAULT_MAX_CONCURRENT_OBSCURA;
}

function maxObscuraQueue(maxConcurrent = maxConcurrentObscura()): number {
  return process.env.GEN_UI_LINT_CONCURRENCY
    ? Math.max(DEFAULT_MAX_OBSCURA_QUEUE, maxConcurrent * 8)
    : DEFAULT_MAX_OBSCURA_QUEUE;
}

type QueueWaiter = {
  resolve: () => void;
  reject: (err: Error) => void;
  cleanup: () => void;
};

let activeAppObscura = 0;
const appObscuraQueue: QueueWaiter[] = [];

function acquireAppObscuraSlot(signal?: AbortSignal): Promise<() => void> {
  if (signal?.aborted) return Promise.reject(new Error("lint aborted"));
  const maxConcurrent = maxConcurrentObscura();
  const maxQueue = maxObscuraQueue(maxConcurrent);
  const makeRelease = () => {
    let released = false;
    return () => {
      if (released) return;
      released = true;
      const next = appObscuraQueue.shift();
      if (next) {
        next.cleanup();
        next.resolve();
      } else {
        activeAppObscura = Math.max(0, activeAppObscura - 1);
      }
    };
  };
  if (activeAppObscura < maxConcurrent) {
    activeAppObscura++;
    return Promise.resolve(makeRelease());
  }
  if (appObscuraQueue.length >= maxQueue) {
    return Promise.reject(new WidgetLintBusyError("app lint queue is full, retry shortly"));
  }
  return new Promise<() => void>((resolve, reject) => {
    const onAbort = () => {
      const idx = appObscuraQueue.indexOf(waiter);
      if (idx >= 0) appObscuraQueue.splice(idx, 1);
      waiter.cleanup();
      reject(new Error("lint aborted"));
    };
    const waiter: QueueWaiter = {
      resolve: () => resolve(makeRelease()),
      reject,
      cleanup: () => signal?.removeEventListener("abort", onAbort),
    };
    appObscuraQueue.push(waiter);
    signal?.addEventListener("abort", onAbort, { once: true });
    if (signal?.aborted) onAbort();
  });
}

async function sleepAbortable(ms: number, signal?: AbortSignal): Promise<void> {
  if (!signal) {
    await Bun.sleep(ms);
    return;
  }
  if (signal.aborted) return;
  await new Promise<void>((resolve) => {
    const onAbort = () => {
      clearTimeout(timer);
      resolve();
    };
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal.addEventListener("abort", onAbort, { once: true });
  });
}

/* ---------------- Obscura multi-file app lint page ---------------- */

type PageError = AppLintError & { virtualFile?: string };
type LintPageResult = {
  errors?: PageError[];
  warnings?: string[];
  output?: string[];
  notes?: string[];
  done?: boolean;
};

function compileAppTestModule(
  testSource: string,
  entrySpec: string,
  modules: BundledAppModule[],
  entryDir: string,
): { ok: true; code: string; map: SourceMapIndex | null } | { ok: false; errors: AppLintError[] } {
  const knownPaths = new Set<string>(modules.map((m) => m.path));
  const specByPath = new Map<string, string>(modules.map((m) => [m.path, m.virtualSpec]));

  // Rewrite bare `"app"` / `"./app"` / `"./App"` references to a safe placeholder
  // relative path so the test module passes `sanitizeModelModule` cleanly.
  const entrySentinel = "./__lint_app_entry__";
  knownPaths.add("__lint_app_entry__");
  specByPath.set("__lint_app_entry__", entrySpec);

  const rewrittenSpec = testSource.replace(
    /(from\s*|\bimport\s*(?:\(\s*)?)(["'])(\.\/)?(?:app|App)(\.tsx?)?\2/g,
    `$1$2${entrySentinel}$2`,
  );

  let sucraseCode: string;
  let sucraseMap: object;
  try {
    const out = transform(rewrittenSpec, {
      transforms: ["typescript", "jsx"],
      disableESTransforms: true,
      jsxPragma: "React.createElement",
      jsxFragmentPragma: "React.Fragment",
      production: true,
      filePath: "test.tsx",
      sourceMapOptions: { compiledFilename: "test.js" },
    });
    sucraseCode = out.code;
    sucraseMap = out.sourceMap as unknown as object;
  } catch (err) {
    const loc = (err as { loc?: { line?: number; column?: number } }).loc;
    const msg = err instanceof Error ? err.message.replace(/^Error transforming [^:]+: /, "") : String(err);
    const pos = typeof loc?.line === "number" ? { line: loc.line, column: loc.column ?? 0 } : undefined;
    return {
      ok: false,
      errors: [{ file: "test", phase: "test", line: pos?.line, column: pos?.column, message: withFrame(msg, testSource, pos) }],
    };
  }

  const rootPrefixed = Array.from(knownPaths).map((p) => `./${p}`);
  const sanitized = sanitizeModelModule(sucraseCode, {
    allowAppKit: true,
    allowEsmSh: false,
    allowRelativeSpecifiers: new Set([...knownPaths, ...rootPrefixed, entrySentinel]),
    currentFile: entryDir ? `${entryDir}/__test__.tsx` : "__test__.tsx",
  });
  if (!sanitized.ok) {
    const sucraseMappings = (sucraseMap as { mappings?: string | number[][][] }).mappings;
    const sucraseIdx = sucraseMappings ? new SourceMapIndex(sucraseMappings) : null;
    const pos = sanitized.errorLoc?.line
      ? sucraseIdx?.originalPositionFor(sanitized.errorLoc.line, sanitized.errorLoc.column ?? 0) ?? {
          line: sanitized.errorLoc.line,
          column: sanitized.errorLoc.column ?? 0,
        }
      : undefined;
    return {
      ok: false,
      errors: [{ file: "test", phase: "test", line: pos?.line, column: pos?.column, message: withFrame(sanitized.error, testSource, pos) }],
    };
  }

  const chained = remapping([sanitized.map as never, sucraseMap as never], () => null);
  const mapIndex = new SourceMapIndex(chained.mappings as string | number[][][]);

  if (sanitized.stripped.length > 0) {
    return {
      ok: false,
      errors: sanitized.stripped.map((f) => {
        const orig = f.line ? mapIndex.originalPositionFor(f.line, f.column ?? 0) ?? { line: f.line, column: f.column ?? 0 } : undefined;
        return {
          file: "test",
          phase: "test" as const,
          line: orig?.line,
          column: orig?.column,
          message: withFrame(`${f.reason} — forbidden in app test`, testSource, orig),
        };
      }),
    };
  }

  // Rewrite relative specifiers in test code to their virtual specifiers.
  const ms = new MagicString(sanitized.code);
  const ast = parse(sanitized.code, { ecmaVersion: "latest", sourceType: "module" }) as AnyNode;
  const rewriteTestSrc = (srcNode: AnyNode) => {
    if (!srcNode || srcNode.type !== "Literal" || typeof srcNode.value !== "string") return;
    const raw = srcNode.value;
    if (raw === entrySentinel) {
      ms.overwrite(srcNode.start, srcNode.end, JSON.stringify(entrySpec));
      return;
    }
    if (!raw.startsWith("./") && !raw.startsWith("../")) return;
    const fromCandidate = entryDir ? `${entryDir}/__test__.tsx` : "__test__.tsx";
    const resolved =
      resolveRelativeTarget(raw, fromCandidate, knownPaths) ??
      resolveRelativeTarget(raw, "__test__.tsx", knownPaths);
    if (resolved && specByPath.has(resolved)) {
      ms.overwrite(srcNode.start, srcNode.end, JSON.stringify(specByPath.get(resolved)!));
    }
  };
  walk.simple(ast, {
    ImportDeclaration(n: AnyNode) { rewriteTestSrc(n.source); },
    ExportNamedDeclaration(n: AnyNode) { if (n.source) rewriteTestSrc(n.source); },
    ExportAllDeclaration(n: AnyNode) { rewriteTestSrc(n.source); },
    ImportExpression(n: AnyNode) { rewriteTestSrc(n.source); },
  });

  const code = `${escapeScriptClose(ms.toString())}
;export default (async () => {
  if (typeof test === "function") { await test(); }
  else if (typeof run === "function") { await run(); }
})();`;
  return { ok: true, code, map: mapIndex };
}

const MAX_SCREENSHOT_BYTES = 3 * 1024 * 1024;
const PNG_MAGIC = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);

function normalizeLintTheme(raw?: unknown): "dark" | "light" {
  return raw === "light" ? "light" : "dark";
}

function normalizeLintViewport(raw?: AppFrontendLintViewport): { width: number; height: number } | undefined {
  if (!raw || typeof raw !== "object") return undefined;
  const hasW = typeof raw.width === "number" && Number.isFinite(raw.width) && raw.width > 0;
  const hasH = typeof raw.height === "number" && Number.isFinite(raw.height) && raw.height > 0;
  if (!hasW && !hasH) return undefined;
  const width = Math.max(320, Math.min(1920, Math.round(hasW ? raw.width! : 1280)));
  const height = Math.max(320, Math.min(1440, Math.round(hasH ? raw.height! : 720)));
  return { width, height };
}

function appLintPageHTML(params: {
  importMap: string;
  appCss: string;
  meta: Record<string, unknown>;
  mockRpc: Record<string, unknown>;
  entrySpec: string;
  hasTest: boolean;
  captureScreenshot: boolean;
  theme: "dark" | "light";
  viewport?: { width: number; height: number };
}): string {
  const viewportCss = params.viewport
    ? `\n#app-root { width: ${params.viewport.width}px; max-width: ${params.viewport.width}px; height: ${params.viewport.height}px; min-height: ${params.viewport.height}px; overflow: auto; }\n#app-root .app-shell, #app-root .gu-app-shell { min-height: 100%; }`
    : "";
  return `<!doctype html>
<html data-theme="${params.theme}"><head><meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="${LINT_PAGE_CSP}">
<style>${WIDGET_BASE_CSS}\n${APP_KIT_CSS}\n${escapeStyleClose(params.appCss)}${viewportCss}</style>
</head><body>
<div id="app-root"></div>
<script>window.__APP_META__ = ${serializeSafeScriptJson(params.meta)};</script>
<script>
(function () {
  var MOCK_RPC = ${serializeSafeScriptJson(params.mockRpc)};
  window.addEventListener("message", function (ev) {
    var d = ev.data;
    if (!d || typeof d !== "object" || d.__app !== "rpc" || typeof d.reqId !== "string") return;
    var reqId = d.reqId;
    var method = typeof d.method === "string" ? d.method : "";
    var isStream = !!d.stream;
    var hasMock = Object.prototype.hasOwnProperty.call(MOCK_RPC, method);
    var val = hasMock ? MOCK_RPC[method] : (isStream ? "Mock response" : {});
    setTimeout(function () {
      if (val && typeof val === "object" && !Array.isArray(val) && typeof val.__error === "string") {
        window.postMessage({ __app: "rpcError", reqId: reqId, error: val.__error }, "*");
        return;
      }
      if (isStream) {
        var text = typeof val === "string" ? val : JSON.stringify(val);
        window.postMessage({ __app: "rpcStream", reqId: reqId, delta: text }, "*");
        window.postMessage({ __app: "rpcDone", reqId: reqId, data: val }, "*");
      } else {
        window.postMessage({ __app: "rpcDone", reqId: reqId, data: val }, "*");
      }
    }, 5);
  });
})();
</script>
<script>${escapeScriptClose(REACT_RUNTIME_JS)}</script>
<script>${escapeScriptClose(WEBGL_POLYFILL_JS)}</script>
<script>${escapeScriptClose(SVG_METRICS_POLYFILL_JS)}</script>
<script>${escapeScriptClose(BROWSER_SHIMS_JS)}</script>
<script type="importmap">${escapeScriptClose(params.importMap)}</script>
<script>${escapeScriptClose(buildRuntimeScript({ stateJSON: "{}", lintMode: true, appMode: true }))}</script>
<script>
(function () {
  var origRaf = window.requestAnimationFrame;
  var origCancelRaf = window.cancelAnimationFrame;
  var origSetTimeout = window.setTimeout;
  var origSetInterval = window.setInterval;
  var origClearInterval = window.clearInterval;
  var activeIntervals = new Set();
  var activeRafs = new Set();
  var H = {
    origRaf: origRaf,
    origCancelRaf: origCancelRaf,
    origSetTimeout: origSetTimeout,
    origSetInterval: origSetInterval,
    origClearInterval: origClearInterval,
    activeIntervals: activeIntervals,
    activeRafs: activeRafs,
    trackResources: false
  };
  window.__lint_harness = H;
  function blockStorage(name) {
    try {
      Object.defineProperty(window, name, {
        configurable: true,
        get: function () {
          var msg = name + " is blocked in the sandboxed Personal App iframe — persist data through your app backend RPC instead";
          if (typeof DOMException === "function") throw new DOMException(msg, "SecurityError");
          throw new Error(msg);
        }
      });
    } catch (_) {}
  }
  blockStorage("localStorage");
  blockStorage("sessionStorage");

  if (typeof origRaf === "function") {
    window.requestAnimationFrame = function (cb) {
      if (typeof cb !== "function") return origRaf.call(window, cb);
      var track = H.trackResources && cb.name !== "__flushHeight";
      var idRef = 0;
      idRef = origRaf.call(window, function (ts) {
        if (track) activeRafs.delete(idRef);
        try { return cb(ts); } catch (e) { window.__lint_push("render", e, "requestAnimationFrame error"); }
      });
      if (track) activeRafs.add(idRef);
      return idRef;
    };
  }
  if (typeof origCancelRaf === "function") {
    window.cancelAnimationFrame = function (id) {
      activeRafs.delete(id);
      return origCancelRaf.call(window, id);
    };
  }
  if (typeof origSetTimeout === "function") {
    window.setTimeout = function (cb, delay) {
      if (typeof cb !== "function") return origSetTimeout.apply(window, arguments);
      var extra = Array.prototype.slice.call(arguments, 2);
      return origSetTimeout.call(window, function () {
        try { return cb.apply(this, extra); } catch (e) { window.__lint_push("render", e, "setTimeout error"); }
      }, delay);
    };
  }
  if (typeof origSetInterval === "function") {
    window.setInterval = function (cb, delay) {
      var id;
      if (typeof cb !== "function") {
        id = origSetInterval.apply(window, arguments);
      } else {
        var extra = Array.prototype.slice.call(arguments, 2);
        id = origSetInterval.call(window, function () {
          try { return cb.apply(this, extra); } catch (e) { window.__lint_push("render", e, "setInterval error"); }
        }, delay);
      }
      if (H.trackResources) activeIntervals.add(id);
      return id;
    };
  }
  if (typeof origClearInterval === "function") {
    window.clearInterval = function (id) {
      activeIntervals.delete(id);
      return origClearInterval.call(window, id);
    };
  }

  window.__lint_result = { errors: [], warnings: [], output: [], notes: [], done: false };
  window.assert = function (cond, msg) {
    if (!cond) throw new Error(msg ? "Assertion failed: " + String(msg) : "Assertion failed");
  };
  window.setInputValue = function (el, val) {
    if (!el) throw new Error("setInputValue: element is null");
    var tag = String(el.tagName || "").toUpperCase();
    var proto = tag === "TEXTAREA"
      ? window.HTMLTextAreaElement && window.HTMLTextAreaElement.prototype
      : tag === "SELECT"
        ? window.HTMLSelectElement && window.HTMLSelectElement.prototype
        : window.HTMLInputElement && window.HTMLInputElement.prototype;
    var desc = proto && Object.getOwnPropertyDescriptor(proto, "value");
    if (desc && typeof desc.set === "function") {
      desc.set.call(el, String(val == null ? "" : val));
    } else {
      el.value = String(val == null ? "" : val);
    }
    el.dispatchEvent(new Event("input", { bubbles: true }));
    el.dispatchEvent(new Event("change", { bubbles: true }));
  };
  window.__lint_warn = function (msg) {
    var s = String(msg || "").trim().slice(0, 600);
    if (!s) return;
    var list = window.__lint_result.warnings;
    if (list.length >= 24 || list.indexOf(s) >= 0) return;
    list.push(s);
  };
  window.__lint_pos = function (e) {
    var s = ((e && e.stack) || "") + "";
    var m = /(?:app\\/)?(m\\d+\\.js|test\\.js):(\\d+):(\\d+)/.exec(s);
    if (m) return { virtualFile: m[1], line: parseInt(m[2], 10), column: parseInt(m[3], 10) };
    return { virtualFile: "m0.js", line: (e && e.lineno) || undefined, column: undefined };
  };
  window.__lint_push = function (phase, e, fallback) {
    var p = window.__lint_pos(e);
    window.__lint_result.errors.push({
      phase: phase,
      message: String((e && e.message) || e || fallback).slice(0, 2000),
      line: p.line,
      column: p.column,
      virtualFile: p.virtualFile
    });
  };
  var origConsoleError = console.error;
  if (typeof origConsoleError === "function") {
    console.error = function () {
      try {
        var parts = [];
        var firstErrObj = null;
        for (var i = 0; i < arguments.length; i++) {
          var a = arguments[i];
          if (a instanceof Error) {
            if (!firstErrObj) firstErrObj = a;
            parts.push(a.message || String(a));
          } else if (typeof a === "string") {
            parts.push(a);
          } else {
            try { parts.push(JSON.stringify(a)); } catch (_) { parts.push(String(a)); }
          }
        }
        var msg = parts.join(" ").trim();
        if (msg) {
          var isSevere = !!firstErrObj || /Maximum update depth|Invalid hook call|Rendered more hooks|Rendered fewer hooks|Objects are not valid as a React child|TypeError:|ReferenceError:|RangeError:|SyntaxError:/i.test(msg);
          if (isSevere) window.__lint_push("render", firstErrObj || { message: "console.error: " + msg.slice(0, 600) }, "console.error");
        }
      } catch (_) {}
      return origConsoleError.apply(this, arguments);
    };
  }
  window.__gu.onError(function (e) { window.__lint_push("render", e, "app error"); });
  window.addEventListener("error", function (ev) {
    window.__lint_push("render", ev.error || ev, ev.message || "uncaught error");
  });
  window.addEventListener("unhandledrejection", function (ev) {
    window.__lint_push("render", ev.reason || ev, "unhandled rejection");
  });
})();
</script>
<script type="module">
const R = window.__lint_result;
const H = window.__lint_harness;
async function phase(name, spec, runFn) {
  const before = R.errors.length;
  try {
    const mod = await import(spec);
    if (runFn) await runFn(mod);
  } catch (e) {
    window.__lint_push(name, e, "phase error");
  }
  return R.errors.length === before;
}
const pumpFrames = (minFrames, minMs) => new Promise((r) => {
  const t0 = Date.now();
  let frames = 0;
  let settled = false;
  const finish = () => { if (!settled) { settled = true; r(); } };
  const guard = H.origSetTimeout.call(window, finish, Math.max(minMs + 400, 500));
  const tick = () => {
    if (settled) return;
    frames++;
    if (frames >= minFrames && Date.now() - t0 >= minMs) {
      clearTimeout(guard);
      finish();
    } else {
      H.origRaf.call(window, tick);
    }
  };
  H.origRaf.call(window, tick);
});
const visibleText = () => {
  const root = document.getElementById("app-root") || document.body;
  if (!root) return "";
  return (typeof root.innerText === "string" ? root.innerText : root.textContent) || "";
};
const checkVisible = (stage) => {
  const txt = visibleText();
  const m = /\\bNaN\\b|\\bundefined\\b|\\[object Object\\]/.exec(txt);
  if (m) {
    const idx = m.index;
    const snippet = txt.slice(Math.max(0, idx - 30), Math.min(txt.length, idx + m[0].length + 30)).replace(/\\s+/g, " ").trim();
    window.__lint_push("render", { message: 'visible UI rendered "' + m[0] + '" (' + stage + '): "...' + snippet + '..."' }, "broken visible text");
  }
};

H.trackResources = true;
const renderOk = await phase("render", ${JSON.stringify(params.entrySpec)});
await pumpFrames(6, 280);
if (renderOk) {
  R.output.push("render: ok");
  checkVisible("after mount");
}
${params.hasTest
  ? `if (await phase("test", "./test.js", (mod) => mod.default)) R.output.push("test: ok");
await pumpFrames(4, 160);
if (renderOk) {
  checkVisible("after test");
}`
  : ""}
${params.captureScreenshot
  ? ""
  : `if (renderOk) {
  // Exercise safe nav items & inactive chips/tabs to catch click-handler crashes
  const navBtns = Array.from(document.querySelectorAll(".app-nav-item:not(.is-active), [role='tab']:not([aria-selected='true'])")).slice(0, 4);
  for (const btn of navBtns) {
    if (!btn.isConnected || btn.disabled) continue;
    try { btn.click(); } catch (e) { window.__lint_push("render", e, "nav click error"); }
    await pumpFrames(2, 40);
    checkVisible("after navigation");
  }
  try {
    if (window.__gu && typeof window.__gu.destroy === "function") window.__gu.destroy();
  } catch (e) {
    window.__lint_push("render", e, "unmount cleanup error");
  }
  await new Promise((r) => H.origSetTimeout.call(window, r, 60));
  if (H.activeIntervals.size > 0) {
    window.__lint_warn("resource leak after unmount: " + H.activeIntervals.size + " active setInterval timer(s) were not cleared");
  }
  if (H.activeRafs.size > 0) {
    window.__lint_warn("resource leak after unmount: " + H.activeRafs.size + " active requestAnimationFrame loop(s) were not cancelled");
  }
  for (const id of Array.from(H.activeIntervals)) { try { H.origClearInterval.call(window, id); } catch {} }
  for (const id of Array.from(H.activeRafs)) { try { H.origCancelRaf.call(window, id); } catch {} }
}`}
R.done = true;
</script>
</body></html>`;
}

interface ObscuraOnceResult {
  parsed: LintPageResult | null;
  raw: string;
  stderr: string;
  aborted?: boolean;
  screenshotBase64?: string;
  screenshotWidth?: number;
  screenshotHeight?: number;
}

function parseObscuraOutput(out: string): {
  parsed: LintPageResult | null;
  captureWidth?: number;
  captureHeight?: number;
} {
  if (!out) return { parsed: null };
  let obj: unknown;
  try {
    obj = JSON.parse(out);
  } catch {
    return { parsed: null };
  }
  if (typeof obj === "string") {
    try {
      obj = JSON.parse(obj);
    } catch {
      return { parsed: null };
    }
  }
  if (!obj || typeof obj !== "object" || Array.isArray(obj)) {
    return { parsed: null };
  }
  const rec = obj as Record<string, unknown>;
  let captureWidth: number | undefined;
  let captureHeight: number | undefined;
  if (rec.captureState && typeof rec.captureState === "object" && !Array.isArray(rec.captureState)) {
    const cs = rec.captureState as Record<string, unknown>;
    if (typeof cs.innerWidth === "number" && Number.isFinite(cs.innerWidth) && cs.innerWidth > 0) {
      captureWidth = Math.round(cs.innerWidth);
    }
    if (typeof cs.innerHeight === "number" && Number.isFinite(cs.innerHeight) && cs.innerHeight > 0) {
      captureHeight = Math.round(cs.innerHeight);
    }
  }
  if ("evaluation" in rec) {
    const ev = rec.evaluation;
    if (typeof ev === "string") {
      try {
        const inner = JSON.parse(ev);
        if (inner && typeof inner === "object" && !Array.isArray(inner)) {
          return { parsed: inner as LintPageResult, captureWidth, captureHeight };
        }
      } catch {
        return { parsed: null, captureWidth, captureHeight };
      }
      return { parsed: null, captureWidth, captureHeight };
    }
    if (ev && typeof ev === "object" && !Array.isArray(ev)) {
      return { parsed: ev as LintPageResult, captureWidth, captureHeight };
    }
    return { parsed: null, captureWidth, captureHeight };
  }
  return { parsed: rec as LintPageResult, captureWidth, captureHeight };
}

function readValidatedScreenshotPng(
  screenshotPath: string,
  captureWidth?: number,
  captureHeight?: number,
): { base64: string; width?: number; height?: number } | null {
  try {
    if (!existsSync(screenshotPath)) return null;
    const st = statSync(screenshotPath);
    if (!st.isFile() || st.size <= 0 || st.size > MAX_SCREENSHOT_BYTES) return null;
    const buf = readFileSync(screenshotPath);
    if (buf.length < 24 || buf.length > MAX_SCREENSHOT_BYTES) return null;
    for (let i = 0; i < PNG_MAGIC.length; i++) {
      if (buf[i] !== PNG_MAGIC[i]) return null;
    }
    if (buf.subarray(12, 16).toString("ascii") !== "IHDR") return null;
    const ihdrW = buf.readUInt32BE(16);
    const ihdrH = buf.readUInt32BE(20);
    const width = ihdrW > 0 ? ihdrW : captureWidth;
    const height = ihdrH > 0 ? ihdrH : captureHeight;
    return { base64: buf.toString("base64"), width, height };
  } catch {
    return null;
  }
}

async function obscuraOnce(
  binary: string,
  htmlPath: string,
  timeoutS: number,
  signal?: AbortSignal,
  screenshotPath?: string,
): Promise<ObscuraOnceResult> {
  if (signal?.aborted) return { parsed: null, raw: "", stderr: "", aborted: true };
  if (screenshotPath) {
    try {
      if (existsSync(screenshotPath)) rmSync(screenshotPath, { force: true });
    } catch {}
  }
  let proc;
  try {
    const cmd = [
      binary,
      "fetch",
      pathToFileURL(htmlPath).href,
      "--eval",
      "JSON.stringify(window.__lint_result)",
      "--quiet",
      ...(screenshotPath ? ["-s", screenshotPath] : []),
      "--timeout",
      String(timeoutS),
    ];
    proc = Bun.spawn(cmd, { stdout: "pipe", stderr: "pipe" });
  } catch (e) {
    return {
      parsed: null,
      raw: "",
      stderr: `lint browser cannot start (${e instanceof Error ? e.message : String(e)})`,
    };
  }
  const killProc = () => {
    try { proc.kill(); } catch {}
  };
  const killer = setTimeout(killProc, timeoutS * 1000 + 2000);
  const onAbort = () => killProc();
  signal?.addEventListener("abort", onAbort, { once: true });
  if (signal?.aborted) killProc();
  let stdout: string;
  let stderr: string;
  try {
    [stdout, stderr] = await Promise.all([
      new Response(proc.stdout).text(),
      new Response(proc.stderr).text(),
      proc.exited,
    ]);
  } finally {
    clearTimeout(killer);
    signal?.removeEventListener("abort", onAbort);
  }
  if (signal?.aborted) return { parsed: null, raw: "", stderr: "", aborted: true };
  const out = stdout.trim();
  const { parsed, captureWidth, captureHeight } = parseObscuraOutput(out);
  let screenshotBase64: string | undefined;
  let screenshotWidth = captureWidth;
  let screenshotHeight = captureHeight;
  if (screenshotPath && parsed?.done) {
    const png = readValidatedScreenshotPng(screenshotPath, captureWidth, captureHeight);
    if (png) {
      screenshotBase64 = png.base64;
      screenshotWidth = png.width;
      screenshotHeight = png.height;
    }
  }
  return {
    parsed,
    raw: out,
    stderr,
    screenshotBase64,
    screenshotWidth,
    screenshotHeight,
  };
}

function finalizeAppPageError(
  e: PageError,
  modulesByVirtualFile: Map<string, BundledAppModule>,
  testSource: string,
  testMap: SourceMapIndex | null,
): AppLintError {
  if (e.virtualFile === "test.js" || e.phase === "test") {
    let pos: SourcePosition | undefined;
    if (e.line && testMap) {
      pos = testMap.originalPositionFor(e.line, typeof e.column === "number" && e.column > 0 ? e.column - 1 : 0) ?? {
        line: e.line,
        column: 0,
      };
    } else if (e.line) {
      pos = { line: e.line, column: 0 };
    }
    return {
      file: "test",
      phase: e.phase,
      line: pos?.line,
      column: pos?.column,
      message: withFrame(String(e.message || "").slice(0, 2000), testSource, pos),
    };
  }
  const mod = modulesByVirtualFile.get(e.virtualFile || "m0.js") ?? modulesByVirtualFile.get("m0.js");
  let pos: SourcePosition | undefined;
  if (e.line && mod?.map) {
    pos = mod.map.originalPositionFor(e.line, typeof e.column === "number" && e.column > 0 ? e.column - 1 : 0) ?? {
      line: e.line,
      column: 0,
    };
  } else if (e.line) {
    pos = { line: e.line, column: 0 };
  }
  const baseMsg = mod ? `${mod.path}: ${String(e.message || "").slice(0, 2000)}` : String(e.message || "").slice(0, 2000);
  return {
    file: mod?.path,
    phase: e.phase,
    line: pos?.line,
    column: pos?.column,
    message: mod ? withFrame(baseMsg, mod.originalSource, pos) : baseMsg,
  };
}

function dedupeAppErrors(errors: AppLintError[]): AppLintError[] {
  const seen = new Set<string>();
  return errors.filter((e) => {
    const key = `${e.phase}\u0000${e.file || ""}\u0000${e.message.split("\n")[0]}`;
    if (seen.has(key)) return false;
    seen.add(key);
    return true;
  });
}

/**
 * Full multi-file Personal App frontend lint:
 * compile + AST audit + canvas CSS-var audit + Obscura headless browser render & optional test.
 */
export async function runAppFrontendLint(req: AppFrontendLintRequest): Promise<AppFrontendLintResult> {
  const started = Date.now();
  try {
    const bundled = bundleAppFrontend({ entry: req.entry, files: req.files });
    if (!bundled.ok) {
      return {
        ok: false,
        errors: bundled.errors,
        warnings: bundled.warnings,
        output: "",
        durationMs: Date.now() - started,
      };
    }

    const staticErrors: AppLintError[] = [];
    for (const mod of bundled.modules) {
      if (!SCRIPT_EXT_RE.test(mod.path)) continue;
      for (const f of auditCanvasCssVars(mod.code)) {
        const orig = f.line && mod.map
          ? mod.map.originalPositionFor(f.line, f.column ?? 0) ?? { line: f.line, column: f.column ?? 0 }
          : (f.line ? { line: f.line, column: f.column ?? 0 } : undefined);
        staticErrors.push({
          file: mod.path,
          phase: "audit",
          line: orig?.line,
          column: orig?.column,
          message: withFrame(`${mod.path}: ${f.reason}`, mod.originalSource, orig),
        });
      }
    }
    if (staticErrors.length > 0) {
      return {
        ok: false,
        errors: staticErrors,
        warnings: bundled.warnings,
        output: "",
        durationMs: Date.now() - started,
      };
    }

    const entryDir = bundled.entry.includes("/")
      ? bundled.entry.slice(0, bundled.entry.lastIndexOf("/"))
      : "";
    let compiledTest: { code: string; map: SourceMapIndex | null } | null = null;
    const testSource = typeof req.test === "string" ? req.test : "";
    if (testSource.trim()) {
      const testRes = compileAppTestModule(testSource, bundled.entrySpec, bundled.modules, entryDir);
      if (!testRes.ok) {
        return {
          ok: false,
          errors: testRes.errors,
          warnings: bundled.warnings,
          output: "",
          durationMs: Date.now() - started,
        };
      }
      compiledTest = { code: testRes.code, map: testRes.map };
    }

    const releaseSlot = await acquireAppObscuraSlot(req.signal);
    let binary: string;
    try {
      try {
        binary = await ensureObscuraBrowser();
      } catch (e) {
        return {
          ok: false,
          errors: [{ phase: "render", message: `lint browser unavailable: ${e instanceof Error ? e.message : String(e)}` }],
          warnings: bundled.warnings,
          output: "",
          durationMs: Date.now() - started,
        };
      }

      const dir = mkdtempSync(path.join(tmpdir(), "apps-lint-"));
      try {
        const appDir = path.join(dir, "app");
        mkdirSync(appDir, { recursive: true });

        const kitSource = buildKitModule();
        const appKitSource = buildAppKitModule();
        const reactShimSource = buildReactShimModule();

        const reactShimPath = path.join(dir, "react-shim.js");
        const kitPath = path.join(dir, "kit.js");
        const appKitPath = path.join(dir, "app-kit.js");
        writeFileSync(reactShimPath, reactShimSource);
        writeFileSync(kitPath, kitSource);
        writeFileSync(appKitPath, appKitSource);

        const extraImports: Record<string, string> = {};
        const modulesByVirtualFile = new Map<string, BundledAppModule>();
        const combinedSources: string[] = [];

        for (const mod of bundled.modules) {
          const modDiskPath = path.join(appDir, mod.virtualFile);
          writeFileSync(modDiskPath, mod.code);
          extraImports[mod.virtualSpec] = pathToFileURL(modDiskPath).href;
          modulesByVirtualFile.set(mod.virtualFile, mod);
          combinedSources.push(mod.code);
        }
        if (compiledTest) {
          writeFileSync(path.join(dir, "test.js"), compiledTest.code);
          combinedSources.push(compiledTest.code);
        }

        const allCode = combinedSources.join("\n");
        const extraKitScan =
          (allCode.includes(KIT_MODULE_SPECIFIER) ? `\n${kitSource}` : "") +
          (allCode.includes(APP_KIT_MODULE_SPECIFIER) ? `\n${appKitSource}` : "");
        const libEntries: Record<string, string> = {};
        const copiedLibUrls = new Map<string, string>();
        for (const [spec, file] of referencedLibModules(allCode + extraKitScan, { includeAppOnly: true })) {
          let href = copiedLibUrls.get(file);
          if (!href) {
            const vendorSrc = readVendorFile(file);
            if (vendorSrc == null) continue;
            const libDir = path.join(dir, "lib");
            mkdirSync(libDir, { recursive: true });
            const libDiskPath = path.join(libDir, file);
            writeFileSync(libDiskPath, vendorSrc);
            href = pathToFileURL(libDiskPath).href;
            copiedLibUrls.set(file, href);
          }
          libEntries[spec] = href;
        }
        // Map sibling aliases for any copied app-only bundle (e.g. xterm + addons -> xterm.js).
        for (const [spec, file] of Object.entries(APP_ONLY_LIB_FILES)) {
          const href = copiedLibUrls.get(file);
          if (href && !libEntries[spec]) libEntries[spec] = href;
        }

        const importMap = buildJsxImportMap({
          react: pathToFileURL(reactShimPath).href,
          kit: pathToFileURL(kitPath).href,
          appKit: pathToFileURL(appKitPath).href,
          libs: libEntries,
          extra: extraImports,
        });

        const metaObj: Record<string, unknown> = {
          id: typeof req.appId === "string" && req.appId ? req.appId : "lint-app",
          name: "Personal App",
          description: "",
          capabilities: [],
          backendStatus: "connected",
          ...(req.meta && typeof req.meta === "object" && !Array.isArray(req.meta) ? req.meta : {}),
        };
        const mockRpcObj =
          req.mockRpc && typeof req.mockRpc === "object" && !Array.isArray(req.mockRpc)
            ? req.mockRpc
            : {};

        const captureScreenshot = req.screenshot !== false;
        const theme = normalizeLintTheme(req.theme);
        const viewport = normalizeLintViewport(req.viewport);
        const screenshotPath = captureScreenshot ? path.join(dir, "preview.png") : undefined;

        const htmlPath = path.join(dir, "lint.html");
        writeFileSync(
          htmlPath,
          appLintPageHTML({
            importMap,
            appCss: bundled.appCss,
            meta: metaObj,
            mockRpc: mockRpcObj,
            entrySpec: bundled.entrySpec,
            hasTest: !!compiledTest,
            captureScreenshot,
            theme,
            viewport,
          }),
        );

        const timeoutS = compiledTest ? Math.min(LINT_TIMEOUT_S, TEST_TIMEOUT_S + 6) : LINT_TIMEOUT_S;
        const deadline = Date.now() + timeoutS * 1000;
        let last: Awaited<ReturnType<typeof obscuraOnce>> | null = null;

        for (let attempt = 0; attempt < MAX_OBSCURA_ATTEMPTS && Date.now() < deadline; attempt++) {
          if (req.signal?.aborted) {
            return {
              ok: false,
              errors: [{ phase: compiledTest ? "test" : "render", message: "lint aborted" }],
              warnings: bundled.warnings,
              output: "",
              durationMs: Date.now() - started,
            };
          }
          if (attempt > 0) {
            await sleepAbortable(OBSCURA_RETRY_DELAY_MS, req.signal);
            if (req.signal?.aborted || Date.now() >= deadline) break;
          }
          last = await obscuraOnce(
            binary,
            htmlPath,
            Math.max(2, Math.ceil((deadline - Date.now()) / 1000)),
            req.signal,
            screenshotPath,
          );
          if (last.aborted || req.signal?.aborted) {
            return {
              ok: false,
              errors: [{ phase: compiledTest ? "test" : "render", message: "lint aborted" }],
              warnings: bundled.warnings,
              output: "",
              durationMs: Date.now() - started,
            };
          }
          if (last.stderr.startsWith("lint browser cannot start")) {
            return {
              ok: false,
              errors: [{ phase: "render", message: last.stderr.trim().slice(0, 2000) }],
              warnings: bundled.warnings,
              output: "",
              durationMs: Date.now() - started,
            };
          }
          if (last.parsed?.done) {
            const pageErrors = dedupeAppErrors(
              (last.parsed.errors || []).map((e) =>
                finalizeAppPageError(e, modulesByVirtualFile, testSource, compiledTest?.map ?? null),
              ),
            );
            const pageWarnings = Array.isArray(last.parsed.warnings)
              ? last.parsed.warnings.filter((w): w is string => typeof w === "string" && w.length > 0)
              : [];
            const pageNotes = Array.isArray(last.parsed.notes)
              ? last.parsed.notes.filter((n): n is string => typeof n === "string" && n.length > 0)
              : [];
            const outputLines = Array.isArray(last.parsed.output)
              ? last.parsed.output.filter((l): l is string => typeof l === "string")
              : [];
            const result: AppFrontendLintResult = {
              ok: pageErrors.length === 0,
              errors: pageErrors,
              warnings: Array.from(new Set([...bundled.warnings, ...pageWarnings])),
              notes: pageNotes,
              output: outputLines.join("\n"),
              durationMs: Date.now() - started,
              theme,
            };
            if (captureScreenshot && last.screenshotBase64) {
              result.screenshotBase64 = last.screenshotBase64;
              if (last.screenshotWidth) result.screenshotWidth = last.screenshotWidth;
              if (last.screenshotHeight) result.screenshotHeight = last.screenshotHeight;
            }
            return result;
          }
        }

        const partialErrors = dedupeAppErrors(
          (last?.parsed?.errors || []).map((e) =>
            finalizeAppPageError(e, modulesByVirtualFile, testSource, compiledTest?.map ?? null),
          ),
        );
        return {
          ok: false,
          errors: [
            ...partialErrors,
            { phase: compiledTest ? "test" : "render", message: `lint timed out after ${timeoutS}s` },
          ],
          warnings: bundled.warnings,
          output: "",
          durationMs: Date.now() - started,
        };
      } finally {
        try {
          rmSync(dir, { recursive: true, force: true });
        } catch {}
      }
    } finally {
      releaseSlot();
    }
  } catch (e) {
    if (e instanceof WidgetLintBusyError) throw e;
    return {
      ok: false,
      errors: [{ phase: "compile", message: `internal app lint error: ${e instanceof Error ? e.message : String(e)}` }],
      warnings: [],
      output: "",
      durationMs: Date.now() - started,
    };
  }
}
