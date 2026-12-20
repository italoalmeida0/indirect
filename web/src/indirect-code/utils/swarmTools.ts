import type {
  SwarmBoardMessage,
  SwarmMember,
  SwarmRunState,
  SwarmStateSnapshot,
  SwarmWorkspaceMode,
} from "../types";
import { formatModelDisplayName, type ModelCatalogRef } from "./subagentTools";

function toFiniteInt(v: unknown, fallback = 0): number {
  const n = Number(v);
  return Number.isFinite(n) ? Math.floor(n) : fallback;
}

export const SWARM_TOOL_NAMES = [
  "swarm",
  "post_message",
  "read_board",
  "swarm_wait",
  "swarm_plan",
] as const;

const SWARM_TOOL_SET: ReadonlySet<string> = new Set<string>(SWARM_TOOL_NAMES);

export function isSwarmToolName(name?: string): boolean {
  return Boolean(name && SWARM_TOOL_SET.has(name));
}

export interface ParsedSwarmHref {
  kind: "board";
  seq?: number;
}

/**
 * Parses safe internal `swarm:` markdown links (`swarm:board` or `swarm:board/<seq>`).
 * Returns null for any other scheme, malformed path, or non-positive seq.
 */
export function parseSwarmHref(raw: string): ParsedSwarmHref | null {
  if (typeof raw !== "string") return null;
  const trimmed = raw.trim();
  const match = /^swarm:board(?:\/(\d+))?$/i.exec(trimmed);
  if (!match) return null;
  if (match[1] !== undefined) {
    const seq = Number(match[1]);
    if (!Number.isSafeInteger(seq) || seq <= 0) return null;
    return { kind: "board", seq };
  }
  return { kind: "board" };
}

const SAFE_LOCAL_RASTER_EXT_RE = /[^/\\]\.(?:png|jpe?g|webp|gif|bmp)$/i;
const WINDOWS_DRIVE_PATH_RE = /^[a-zA-Z]:[\\/]/;
const EXPLICIT_SCHEME_RE = /^[a-zA-Z][a-zA-Z0-9+.-]*:/;

function hasControlChar(s: string): boolean {
  for (let i = 0; i < s.length; i++) {
    const code = s.charCodeAt(i);
    if (code <= 0x1f || code === 0x7f) return true;
  }
  return false;
}

/**
 * Recognizes safe local Markdown image paths (`screenshots/home.png`, `./out/chart.jpg`,
 * `C:/...`, `/...`, `$BRAIN_DIR/...`, `$SWARM_SCRATCH/...`, `file:///...`) ONLY when
 * ending with a safe raster extension (`.png`, `.jpg`, `.jpeg`, `.webp`, `.gif`, `.bmp`,
 * ignoring optional `?query`/`#hash`). Strictly rejects dangerous schemes (`javascript:`,
 * `vbscript:`, `data:`, `blob:`, `swarm:`, etc.), protocol-relative `//`, `.svg`, and
 * non-image paths.
 */
export function parseLocalMarkdownImagePath(raw: string): string | null {
  if (typeof raw !== "string") return null;
  const trimmed = raw.trim();
  if (!trimmed || hasControlChar(trimmed)) return null;
  // Disallow protocol-relative URLs and UNC network shares.
  if (trimmed.startsWith("//") || trimmed.startsWith("\\\\")) return null;

  if (EXPLICIT_SCHEME_RE.test(trimmed)) {
    if (WINDOWS_DRIVE_PATH_RE.test(trimmed)) {
      // Windows drive path (e.g. C:/path/img.png or C:\path\img.png)
    } else if (/^file:\/\//i.test(trimmed)) {
      // Explicit file:// or file:/// URL
    } else {
      // Reject http:, https: (handled as external), javascript:, vbscript:, data:, swarm:, etc.
      return null;
    }
  }

  const withoutQueryHash = trimmed.replace(/[?#].*$/, "");
  if (!SAFE_LOCAL_RASTER_EXT_RE.test(withoutQueryHash)) return null;
  return trimmed;
}

export interface LocalFileLinkRef {
  path: string;
  lineStart?: number;
  lineEnd?: number;
}

const LINE_FRAGMENT_RE = /#L(\d+)(?:-L?(\d+))?$/i;

const STANDARD_BARE_FILENAMES = new Set([
  "makefile",
  "gnumakefile",
  "bsdmakefile",
  "dockerfile",
  "containerfile",
  "justfile",
  "gemfile",
  "rakefile",
  "podfile",
  "fastfile",
  "brewfile",
  "vagrantfile",
  "procfile",
  "license",
  "licence",
  "copying",
  "readme",
  "changelog",
  "authors",
  "notice",
  "codeowners",
  "cmakelists.txt",
]);

const KNOWN_LOCAL_FILE_EXTS = new Set([
  // Code & scripts
  "ts", "tsx", "mts", "cts", "js", "jsx", "mjs", "cjs",
  "py", "pyi", "pyw", "ipynb",
  "go", "mod", "sum", "work",
  "rs", "c", "h", "cc", "cpp", "cxx", "hpp", "hh", "hxx",
  "cs", "csx", "java", "kt", "kts", "swift", "m", "mm",
  "rb", "erb", "php", "lua", "r", "rmd", "scala", "sc",
  "dart", "ex", "exs", "erl", "hrl", "clj", "cljs", "hs", "lhs",
  "pl", "pm", "zig", "nim", "sol", "groovy", "gradle", "asm", "s", "wat", "wast",
  "sh", "bash", "zsh", "fish", "ksh", "ps1", "psm1", "bat", "cmd",
  // Web & markup
  "html", "htm", "xhtml", "css", "scss", "sass", "less", "styl",
  "vue", "svelte", "astro", "xml", "xsl", "xsd", "svg", "xaml",
  // Data & config
  "json", "jsonc", "json5", "jsonl", "ndjson",
  "yaml", "yml", "toml", "ini", "cfg", "conf", "env", "properties",
  "sql", "graphql", "gql", "proto", "tf", "tfvars", "cmake", "mk",
  "csv", "tsv", "lock", "diff", "patch", "plist",
  // Docs & text
  "md", "mdx", "markdown", "txt", "rst", "adoc", "tex", "log",
  "pdf", "doc", "docx", "odt", "rtf", "xls", "xlsx", "ods", "ppt", "pptx",
  // Images
  "png", "jpg", "jpeg", "webp", "gif", "bmp", "ico", "avif", "tif", "tiff",
  // Video & audio
  "mp4", "webm", "mov", "mkv", "avi", "m4v", "ogv",
  "mp3", "wav", "ogg", "flac", "aac", "m4a", "opus",
  // Archives & binaries
  "zip", "tar", "gz", "tgz", "bz2", "xz", "7z", "zst", "wasm",
]);

const KNOWN_DOTFILES = new Set([
  ".gitignore",
  ".gitattributes",
  ".gitmodules",
  ".gitconfig",
  ".dockerignore",
  ".npmignore",
  ".eslintignore",
  ".prettierignore",
  ".editorconfig",
  ".npmrc",
  ".yarnrc",
  ".eslintrc",
  ".prettierrc",
  ".babelrc",
  ".swcrc",
  ".env",
  ".bashrc",
  ".zshrc",
  ".profile",
]);

function safeDecodePath(raw: string): string {
  try {
    return decodeURIComponent(raw);
  } catch {
    return raw;
  }
}

/**
 * Recognizes clickable local file and directory links in Markdown (`[label](href)`):
 * - `file:///...` / `file://...` URLs (decodes `%20` safely, strips leading `/` before Windows drive `C:/`)
 * - Explicit relative paths (`./foo/bar.ts`, `../foo.md`, `src/app.tsx`, `docs/plan.md`, `src/`, `./src/`, `src/components/`)
 * - Windows drive paths (`C:/...`, `C:\...`), POSIX absolute paths (`/home/...`, `/abs/dir/`),
 *   `$BRAIN_DIR`, `$BRAIN_DIR/...`, `$SWARM_SCRATCH`, `$SWARM_SCRATCH/...`, `~/...`
 * - Bare filenames with a known extension or standard filename (`README.md`, `package.json`, `Makefile`, `Dockerfile`, `go.mod`, `Cargo.toml`)
 * - Optional `#L10`, `#L10-L25`, `#L10-25` line fragments
 *
 * Strictly rejects `http:`, `https:`, `mailto:`, `tel:`, `javascript:`, `vbscript:`,
 * `data:`, `blob:`, `swarm:`, pure `#anchor` links, empty strings, bare root/dot paths
 * (`/`, `\`, `.`, `..`, `./`, `../`), protocol-relative/UNC URLs (`//server/share`),
 * and scheme-less web domains (`example.com`, `example.com/`, `docs.github.com/en/`).
 */
export function parseLocalMarkdownFileHref(raw: string): LocalFileLinkRef | null {
  if (typeof raw !== "string") return null;
  const trimmed = raw.trim();
  if (!trimmed || hasControlChar(trimmed)) return null;
  if (trimmed.startsWith("#")) return null;
  if (trimmed.startsWith("//") || trimmed.startsWith("\\\\")) return null;

  let lineStart: number | undefined;
  let lineEnd: number | undefined;
  const lineMatch = LINE_FRAGMENT_RE.exec(trimmed);
  if (lineMatch) {
    const start = Number.parseInt(lineMatch[1]!, 10);
    const end = lineMatch[2] ? Number.parseInt(lineMatch[2], 10) : start;
    if (Number.isSafeInteger(start) && start > 0 && Number.isSafeInteger(end) && end > 0) {
      lineStart = Math.min(start, end);
      lineEnd = Math.max(start, end);
    }
  }

  const withoutQueryHash = trimmed.replace(/[?#].*$/, "");
  if (!withoutQueryHash) return null;

  let candidate = withoutQueryHash;
  let fromExplicitLocalScheme = false;

  if (EXPLICIT_SCHEME_RE.test(candidate)) {
    if (WINDOWS_DRIVE_PATH_RE.test(candidate)) {
      candidate = safeDecodePath(candidate);
      fromExplicitLocalScheme = true;
    } else if (/^file:\/\//i.test(candidate)) {
      let rest = candidate.slice("file://".length);
      if (/^localhost\//i.test(rest)) {
        rest = rest.slice("localhost".length);
      }
      // file:///C:/foo -> C:/foo ; file://C:/foo -> C:/foo ; file:///home/u/a -> /home/u/a
      if (/^\/[a-zA-Z]:[\\/]/.test(rest)) {
        rest = rest.slice(1);
      } else if (!rest.startsWith("/") && !WINDOWS_DRIVE_PATH_RE.test(rest)) {
        // Reject remote file://host/share URLs
        return null;
      }
      candidate = safeDecodePath(rest);
      fromExplicitLocalScheme = true;
    } else {
      // Reject http:, https:, mailto:, tel:, javascript:, vbscript:, data:, blob:, swarm:, etc.
      return null;
    }
  } else {
    candidate = safeDecodePath(candidate);
  }

  if (!candidate || hasControlChar(candidate)) return null;
  if (candidate.startsWith("//") || candidate.startsWith("\\\\")) return null;
  // Reject bare root slashes and bare "." / ".." navigation tokens
  if (
    candidate === "/" ||
    candidate === "\\" ||
    candidate === "." ||
    candidate === ".." ||
    candidate === "./" ||
    candidate === ".\\" ||
    candidate === "../" ||
    candidate === "..\\"
  ) {
    return null;
  }

  if (!fromExplicitLocalScheme) {
    const hasPrefix =
      candidate.startsWith("./") ||
      candidate.startsWith("../") ||
      candidate.startsWith(".\\") ||
      candidate.startsWith("..\\") ||
      candidate.startsWith("/") ||
      candidate.startsWith("~/") ||
      candidate.startsWith("~\\") ||
      /^\$(?:BRAIN_DIR|SWARM_SCRATCH|\{(?:BRAIN_DIR|SWARM_SCRATCH)\})(?:$|[\\/])/.test(candidate);

    if (!hasPrefix) {
      const hasSlash = candidate.includes("/") || candidate.includes("\\");
      if (hasSlash) {
        // Reject scheme-less web domains like example.com/, example.com/page, or docs.github.com/en/
        const firstSeg = candidate.split(/[\\/]/)[0] || "";
        if (
          /^(?:[a-zA-Z0-9-]+\.)+(?:com|org|net|edu|gov|biz|info|xyz|io|ai|co|tv|gg|uk|de|fr|jp|br)$/i.test(
            firstSeg,
          )
        ) {
          return null;
        }
      } else {
        // Bare filename: must match a standard filename, known dotfile, or known file extension
        const lower = candidate.toLowerCase();
        if (!STANDARD_BARE_FILENAMES.has(lower) && !KNOWN_DOTFILES.has(lower)) {
          if (lower.startsWith(".env.")) {
            // Allow .env.local, .env.example, etc.
          } else {
            const dot = lower.lastIndexOf(".");
            if (dot <= 0 || dot === lower.length - 1) return null;
            const ext = lower.slice(dot + 1);
            if (!KNOWN_LOCAL_FILE_EXTS.has(ext)) return null;
          }
        }
      }
    }
  }

  return {
    path: candidate,
    ...(lineStart !== undefined ? { lineStart } : {}),
    ...(lineEnd !== undefined ? { lineEnd } : {}),
  };
}

/**
 * URL allowlist used by `TarnavMarkdown.tsx:safeUrl()`.
 * Permits non-image `swarm:board` / `swarm:board/<seq>` links, validated local
 * file links (`parseLocalMarkdownFileHref`), alongside standard `http:`, `https:`,
 * `mailto:`, and `tel:` links. Images permit explicit `http:` / `https:` URLs plus
 * validated local raster image paths (hydrated via `get_session_image`).
 */
export function safeMarkdownUrl(value: string, image: boolean): string | null {
  if (typeof value !== "string") return null;
  const trimmed = value.trim();
  if (!trimmed) return null;
  if (!image) {
    const swarmRef = parseSwarmHref(trimmed);
    if (swarmRef) return trimmed;
    const localFileRef = parseLocalMarkdownFileHref(trimmed);
    if (localFileRef) return trimmed;
    try {
      const base =
        typeof location !== "undefined" && location?.href ? location.href : "http://localhost/";
      const url = new URL(trimmed, base);
      return ["http:", "https:", "mailto:", "tel:"].includes(url.protocol) ? value : null;
    } catch {
      return null;
    }
  }

  // Image: first allow validated local raster image paths
  const localPath = parseLocalMarkdownImagePath(trimmed);
  if (localPath) return localPath;

  // Image: otherwise allow ONLY explicit http:// or https:// URLs
  if (!/^https?:\/\//i.test(trimmed)) return null;
  try {
    const url = new URL(trimmed);
    return url.protocol === "http:" || url.protocol === "https:" ? value : null;
  } catch {
    return null;
  }
}

export const SWARM_AUTHOR_TONE_VARS = [
  "--tone-teal",
  "--tone-sky",
  "--tone-orchid",
  "--tone-violet",
  "--tone-rose",
  "--tone-amber",
  "--tone-green",
] as const;

export type SwarmAuthorToneVar = (typeof SWARM_AUTHOR_TONE_VARS)[number] | "--accent";

/** Deterministic categorical CSS variable for a Swarm author name. */
export function authorToneVar(agent: string): SwarmAuthorToneVar {
  const clean = (agent || "").trim().toLowerCase();
  if (!clean || clean === "coordinator") return "--accent";
  if (clean === "monitor") return "--tone-amber";
  let hash = 2166136261;
  for (let i = 0; i < clean.length; i++) {
    hash ^= clean.charCodeAt(i);
    hash = Math.imul(hash, 16777619);
  }
  return SWARM_AUTHOR_TONE_VARS[(hash >>> 0) % SWARM_AUTHOR_TONE_VARS.length]!;
}

/** Shallow array equality helper for Solid `createMemo` keyed primitive lists. */
export function arrayShallowEqual<T>(a: readonly T[], b: readonly T[]): boolean {
  if (a === b) return true;
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

export interface SwarmMentionUniverse {
  /** Lowercased valid member names (coordinator, all swarm.members incl. killed/monitor, all historical msg.agent). */
  members: ReadonlySet<string>;
  /** Lowercased valid shard group prefixes derived from `/^(.+)-\d+$/` (e.g. "qa" when "qa-1" exists). */
  groupPrefixes: ReadonlySet<string>;
  /** Lowercased valid non-main channels from `swarm.channels` (including archived channels). */
  channels: ReadonlySet<string>;
}

const SHARD_NAME_RE = /^(.+)-\d+$/;

function setsEqual(a: ReadonlySet<string>, b: ReadonlySet<string>): boolean {
  if (a === b) return true;
  if (a.size !== b.size) return false;
  for (const v of a) {
    if (!b.has(v)) return false;
  }
  return true;
}

/** Structural equality comparator for memoizing `buildSwarmMentionUniverse` in Solid components. */
export function swarmMentionUniverseEqual(
  a: SwarmMentionUniverse,
  b: SwarmMentionUniverse,
): boolean {
  return (
    setsEqual(a.members, b.members) &&
    setsEqual(a.groupPrefixes, b.groupPrefixes) &&
    setsEqual(a.channels, b.channels)
  );
}

/**
 * Builds the exact valid `@mention` / `@#channel` universe for a Swarm snapshot:
 * - `"coordinator"` is always valid.
 * - Every member in `swarm.members` (including `coordinator`, `monitor`, and retired/killed members).
 * - Every historical board author in `swarm.messages` (and `swarm.pinnedMessages`).
 * - Every shard group prefix matching `/^(.+)-\d+$/` (e.g. `@qa` when `qa-1` exists).
 * - Non-`"main"` channels present in `swarm.channels` (including archived channels).
 */
export function buildSwarmMentionUniverse(
  swarm: SwarmStateSnapshot | null | undefined,
): SwarmMentionUniverse {
  const members = new Set<string>(["coordinator"]);
  const groupPrefixes = new Set<string>();
  const channels = new Set<string>();

  if (swarm) {
    for (const m of swarm.members ?? []) {
      const clean = (m.name || "").trim().toLowerCase();
      if (clean) members.add(clean);
    }
    for (const msg of swarm.messages ?? []) {
      const clean = (msg.agent || "").trim().toLowerCase();
      if (clean) members.add(clean);
    }
    for (const msg of swarm.pinnedMessages ?? []) {
      const clean = (msg.agent || "").trim().toLowerCase();
      if (clean) members.add(clean);
    }
    for (const name of members) {
      const shardMatch = SHARD_NAME_RE.exec(name);
      if (shardMatch && shardMatch[1]) {
        groupPrefixes.add(shardMatch[1]);
      }
    }
    for (const ch of swarm.channels ?? []) {
      const clean = (ch.name || "").trim().toLowerCase();
      if (clean && clean !== "main") {
        channels.add(clean);
      }
    }
  }

  return { members, groupPrefixes, channels };
}

/**
 * Validates whether a `@token` (or `@#channel`) belongs to the Swarm's real roster,
 * shard group prefixes, `@all`, or real non-main channels. Rejects path-prefixed
 * tokens containing `/` (e.g. `@shared/types`, `@types/node`).
 */
export function isValidSwarmMention(
  token: string,
  universe: SwarmMentionUniverse,
): boolean {
  if (!token) return false;
  const raw = token.trim();
  if (!raw.startsWith("@") || raw.includes("/")) return false;
  if (raw.startsWith("@#")) {
    const ch = raw.slice(2).toLowerCase();
    return Boolean(ch && ch !== "main" && universe.channels.has(ch));
  }
  const target = raw.slice(1).toLowerCase();
  if (!target) return false;
  if (target === "all") return true;
  return universe.members.has(target) || universe.groupPrefixes.has(target);
}

/**
 * Extracts `@mention`, `@all`, and `@#channel` tokens from board text while
 * respecting boundaries (ignoring emails like `user@qa.com` and scoped paths
 * immediately followed by `/` like `@shared/types` or `@types/node`).
 * When `universe` is provided, keeps ONLY mentions valid in that Swarm snapshot.
 */
export function extractSwarmMentions(
  text: string,
  universe?: SwarmMentionUniverse,
): string[] {
  if (!text) return [];
  const out: string[] = [];
  const seen = new Set<string>();
  const re = /(?:^|[^A-Za-z0-9_.-])(@#?[a-zA-Z0-9][a-zA-Z0-9_-]{0,31})(?![A-Za-z0-9_-]|\/)/g;
  let m: RegExpExecArray | null;
  while ((m = re.exec(text)) !== null) {
    const token = m[1]!;
    if (universe && !isValidSwarmMention(token, universe)) continue;
    const key = token.toLowerCase();
    if (!seen.has(key)) {
      seen.add(key);
      out.push(token);
    }
  }
  return out;
}

export type ClassifiedBoardKind = "brief" | "done" | "stall" | "control" | "post";

const DONE_TAG_RE = /(?:^|\s)\[done\](?=\s|$|[.,:;!?)])/i;
const STALL_TAG_RE = /(?:^|\s)\[stall\](?=\s|$|[.,:;!?)])/i;

export function classifyBoardMessage(msg: SwarmBoardMessage): ClassifiedBoardKind {
  if (msg.kind === "control") return "control";
  if (msg.kind === "brief") return "brief";
  if (STALL_TAG_RE.test(msg.text || "")) return "stall";
  if (DONE_TAG_RE.test(msg.text || "")) return "done";
  return "post";
}

export interface ParsedBoardScreenshot {
  path: string;
  caption: string;
}

export interface ParsedBoardBody {
  text: string;
  screenshots: ParsedBoardScreenshot[];
}

const SCREENSHOT_DIRECTIVE_RE = /(?:^|\s)Screenshot:\s*([^\r\n|]+?)(?:\s*\|\s*([^\r\n]+?))?\s*$/i;

/**
 * Parses and strips `Screenshot: <path> | <caption>` directives plus promoted
 * `[done]` / `[stall]` protocol prefixes so Swarm Board cards and Graph replay
 * footers display clean prose with interactive attachment chips.
 */
export function parseBoardMessageBody(
  rawText: string,
  kind: ClassifiedBoardKind,
): ParsedBoardBody {
  const screenshots: ParsedBoardScreenshot[] = [];
  const keptLines: string[] = [];

  for (const rawLine of (rawText || "").split(/\r?\n/)) {
    const match = SCREENSHOT_DIRECTIVE_RE.exec(rawLine);
    if (match) {
      const shotPath = (match[1] || "").trim();
      const shotCaption = (match[2] || "").trim();
      if (shotPath) {
        screenshots.push({ path: shotPath, caption: shotCaption });
      }
      const before = rawLine.slice(0, match.index).trimEnd();
      if (before.trim()) {
        keptLines.push(before);
      }
    } else {
      keptLines.push(rawLine);
    }
  }

  let cleaned = keptLines.join("\n");
  if (kind === "done") {
    cleaned = cleaned.replace(/(^|\s)\[done\](?=\s|$|[.,:;!?)])/i, "$1");
  } else if (kind === "stall") {
    cleaned = cleaned.replace(/(^|\s)\[stall\](?=\s|$|[.,:;!?)])/i, "$1");
  }

  cleaned = cleaned
    .split("\n")
    .map((ln) => ln.replace(/[ \t]{2,}/g, " ").trim())
    .filter((ln, idx, arr) => ln.length > 0 || (idx > 0 && idx < arr.length - 1))
    .join("\n")
    .trim();

  return { text: cleaned, screenshots };
}

export function formatBoardTimestamp(iso: string): string {
  if (!iso) return "";
  const parsed = Date.parse(iso);
  if (!Number.isFinite(parsed)) {
    const timeMatch = /(\d{2}:\d{2})/.exec(iso);
    return timeMatch ? timeMatch[1]! : iso;
  }
  const d = new Date(parsed);
  const hh = String(d.getHours()).padStart(2, "0");
  const mm = String(d.getMinutes()).padStart(2, "0");
  return `${hh}:${mm}`;
}

/** Compact weekday + 12h/locale time label for the Progress screenshot header (e.g. "Sun 3:48 PM"). */
export function formatProgressTimestamp(iso: string): string {
  if (!iso) return "";
  const parsed = Date.parse(iso);
  if (!Number.isFinite(parsed)) return formatBoardTimestamp(iso);
  const d = new Date(parsed);
  try {
    return d.toLocaleString(undefined, {
      weekday: "short",
      hour: "numeric",
      minute: "2-digit",
    });
  } catch {
    return formatBoardTimestamp(iso);
  }
}

/** Exact local date and time label for board timestamp hover tooltips (`data-rc-tip`). */
export function formatBoardTimestampFull(iso: string): string {
  if (!iso) return "";
  const parsed = Date.parse(iso);
  if (!Number.isFinite(parsed)) return iso;
  const d = new Date(parsed);
  try {
    return d.toLocaleString(undefined, {
      year: "numeric",
      month: "short",
      day: "numeric",
      hour: "2-digit",
      minute: "2-digit",
      second: "2-digit",
    });
  } catch {
    return d.toLocaleString();
  }
}

export interface SwarmMemberStatusMeta {
  effectiveState: SwarmRunState;
  label: string;
  icon: string;
  toneClass: string;
  bgActive: boolean;
}

/**
 * Resolves a member's displayed run state: workers with active non-daemon
 * background jobs (`activeBgCount > 0`) stay visually `Working`!
 */
export function swarmMemberStatusMeta(member: Pick<SwarmMember, "runState" | "killed" | "activeBgCount">): SwarmMemberStatusMeta {
  const bgActive = !member.killed && (member.activeBgCount ?? 0) > 0;
  if (bgActive || (!member.killed && member.runState === "working")) {
    return {
      effectiveState: "working",
      label: "Working",
      icon: "iconoven:activity",
      toneClass: "text-accent",
      bgActive,
    };
  }
  if (member.killed || member.runState === "killed") {
    return {
      effectiveState: "killed",
      label: "Killed",
      icon: "iconoven:empty-set",
      toneClass: "text-fg-muted",
      bgActive: false,
    };
  }
  if (member.runState === "stopped") {
    return {
      effectiveState: "stopped",
      label: "Stopped",
      icon: "iconoven:pause-circle",
      toneClass: "text-warning",
      bgActive: false,
    };
  }
  return {
    effectiveState: "waiting",
    label: "Waiting",
    icon: "iconoven:clock",
    toneClass: "text-fg-secondary",
    bgActive: false,
  };
}

export function swarmWorkspaceMeta(mode: SwarmWorkspaceMode | undefined): {
  label: string;
  icon: string;
  tipPrefix: string;
} {
  if (mode === "share") {
    return { label: "worktree", icon: "iconoven:folder-stack", tipPrefix: "Isolated git worktree" };
  }
  if (mode === "branch") {
    return { label: "clone", icon: "iconoven:git-branch", tipPrefix: "Isolated git clone" };
  }
  return { label: "inherit", icon: "iconoven:folder", tipPrefix: "Shared workspace" };
}

export function shortModelLabel(
  model: string,
  displayName?: string,
  catalog?: readonly ModelCatalogRef[],
): string {
  const formatted = formatModelDisplayName(model, displayName, catalog);
  return formatted || "Default model";
}

export function memberDeliveredDone(
  memberName: string,
  messages: readonly SwarmBoardMessage[],
): boolean {
  const target = memberName.trim().toLowerCase();
  if (!target) return false;
  for (let i = messages.length - 1; i >= 0; i--) {
    const msg = messages[i]!;
    if (msg.agent.trim().toLowerCase() !== target) continue;
    if (classifyBoardMessage(msg) === "done") return true;
  }
  return false;
}

/** Counts distinct tracked workers who had delivered `[done]` at or before `seq`.
 * Works accurately even when older board messages were paginated away by subtracting
 * workers whose earliest `[done]` delivery occurred strictly after `seq`. */
export function tasksDoneAtSeq(
  snap: SwarmStateSnapshot,
  seq: number,
  currentDone: number,
  totalCount: number,
  allowedWorkers?: ReadonlySet<string>,
): number {
  const cap = totalCount > 0 ? Math.min(currentDone, totalCount) : currentDone;
  if (!Number.isFinite(seq) || seq <= 0 || snap.messages.length === 0) {
    return Math.max(0, cap);
  }
  const roster = allowedWorkers
    ? new Set(Array.from(allowedWorkers, (w) => w.trim().toLowerCase()).filter(Boolean))
    : null;
  const firstDoneSeq = new Map<string, number>();
  let minLoadedSeq = Number.POSITIVE_INFINITY;
  for (const msg of snap.messages) {
    if (msg.seq < minLoadedSeq) minLoadedSeq = msg.seq;
    const agent = msg.agent.trim().toLowerCase();
    if (!agent || agent === "coordinator" || agent === "monitor") continue;
    if (roster && !roster.has(agent)) continue;
    if (classifyBoardMessage(msg) === "done") {
      const prev = firstDoneSeq.get(agent);
      if (prev === undefined || msg.seq < prev) {
        firstDoneSeq.set(agent, msg.seq);
      }
    }
  }
  const isPaginated = (snap.tailFromSeq ?? 0) > 1 || minLoadedSeq > 1;
  if (isPaginated) {
    // Paginated tail: subtract workers whose first recorded [done] landed after `seq`.
    let doneAfter = 0;
    for (const doneSeq of firstDoneSeq.values()) {
      if (doneSeq > seq) doneAfter++;
    }
    return Math.max(0, Math.min(currentDone - doneAfter, cap));
  }
  let doneAt = 0;
  for (const doneSeq of firstDoneSeq.values()) {
    if (doneSeq <= seq) doneAt++;
  }
  return Math.max(0, Math.min(doneAt, cap));
}

export type DerivedWorkstreamStatus = "active" | "waiting" | "review" | "blocked" | "done" | "stopped";

export interface DerivedWorkerOutcome {
  name: string;
  outcome: DerivedWorkstreamStatus;
  member?: SwarmMember;
  latestSeq?: number;
  taskLine?: string;
}

export interface DerivedSwarmThread {
  id: string;
  title: string;
  goal?: string;
  status: DerivedWorkstreamStatus;
  workers: DerivedWorkerOutcome[];
  doneCount: number;
  stoppedCount: number;
  blockedCount: number;
  totalCount: number;
  latestSeq?: number;
}

export interface DerivedSwarmProgress {
  goalTitle: string;
  goalLine?: string;
  doneCount: number;
  stoppedCount: number;
  activeCount: number;
  blockedCount: number;
  totalCount: number;
  percent: number;
  threads: DerivedSwarmThread[];
  workerOutcomes: Map<string, DerivedWorkerOutcome>;
}

function classifySingleWorkerOutcome(
  name: string,
  member: SwarmMember | undefined,
  messages: readonly SwarmBoardMessage[],
  stalledTarget: string,
  phase: SwarmStateSnapshot["phase"],
): DerivedWorkstreamStatus {
  const delivered = memberDeliveredDone(name, messages);
  if (delivered) return "done";

  const hasActiveBg = Boolean(member && !member.killed && (member.activeBgCount ?? 0) > 0);
  if (member?.hasPendingApproval || member?.lastError || (stalledTarget && stalledTarget === name.toLowerCase())) {
    if (!member?.killed) return "blocked";
  }
  if (hasActiveBg || (member && !member.killed && member.runState === "working")) {
    return "active";
  }
  // Explicitly distinguish stopped (killed/stopped WITHOUT delivering [done]) from done!
  if (member?.killed || member?.runState === "killed" || member?.runState === "stopped") {
    return "stopped";
  }
  // Waiting worker: if it already posted non-brief content (e.g. handoff to reviewer/verifier), classify as review.
  const lower = name.toLowerCase();
  const hasPosted = messages.some((m) => m.agent.toLowerCase() === lower && m.kind !== "brief" && m.kind !== "control");
  if (hasPosted) return "review";
  if (phase === "closed") return "stopped";
  return "active";
}

function aggregateThreadStatus(outcomes: readonly DerivedWorkstreamStatus[]): DerivedWorkstreamStatus {
  if (outcomes.length === 0) return "active";
  if (outcomes.every((s) => s === "done")) return "done";
  if (outcomes.some((s) => s === "blocked")) return "blocked";
  if (outcomes.some((s) => s === "active")) return "active";
  if (outcomes.some((s) => s === "review")) return "review";
  if (outcomes.some((s) => s === "stopped")) return "stopped";
  return "done";
}

/**
 * Computes deterministic Goal progress and grouped Threads/Workstreams from
 * `plan.json` + live roster + board log, explicitly keeping `stopped`
 * (killed or stopped without `[done]`) separate from `done`.
 */
export function deriveSwarmProgress(swarm: SwarmStateSnapshot): DerivedSwarmProgress {
  const goalTitle = swarm.plan?.goal?.title?.trim() || swarm.title || "Swarm";
  const goalLine = swarm.plan?.goal?.line?.trim() || undefined;
  const memberByName = new Map<string, SwarmMember>();
  for (const m of swarm.members) {
    memberByName.set(m.name.toLowerCase(), m);
  }
  const activeStallTarget =
    swarm.phase === "open" && swarm.stallBanner && !swarm.stallBanner.resolved
      ? (swarm.stallBanner.target || "").replace(/^@/, "").trim().toLowerCase()
      : "";

  const mentionUniverse = buildSwarmMentionUniverse(swarm);
  const shardMembersByPrefix = new Map<string, string[]>();
  for (const name of mentionUniverse.members) {
    const shardMatch = SHARD_NAME_RE.exec(name);
    if (shardMatch && shardMatch[1]) {
      const prefix = shardMatch[1];
      const list = shardMembersByPrefix.get(prefix) ?? [];
      list.push(name);
      shardMembersByPrefix.set(prefix, list);
    }
  }

  // Latest seq per worker (either authored by or mentioning them, incl. shard prefix resolution)
  const latestSeqByWorker = new Map<string, number>();
  for (const msg of swarm.messages) {
    if (msg.kind === "control") continue;
    const author = msg.agent.toLowerCase();
    latestSeqByWorker.set(author, Math.max(latestSeqByWorker.get(author) ?? 0, msg.seq));
    for (const mention of extractSwarmMentions(msg.text, mentionUniverse)) {
      if (mention.startsWith("@#")) continue;
      const target = mention.slice(1).toLowerCase();
      if (target === "all") continue;
      if (mentionUniverse.members.has(target)) {
        latestSeqByWorker.set(target, Math.max(latestSeqByWorker.get(target) ?? 0, msg.seq));
      } else {
        const shards = shardMembersByPrefix.get(target);
        if (shards) {
          for (const shard of shards) {
            latestSeqByWorker.set(shard, Math.max(latestSeqByWorker.get(shard) ?? 0, msg.seq));
          }
        }
      }
    }
  }

  const workerOutcomes = new Map<string, DerivedWorkerOutcome>();
  const ensureWorkerOutcome = (rawName: string): DerivedWorkerOutcome => {
    const clean = rawName.trim();
    const key = clean.toLowerCase();
    const existing = workerOutcomes.get(key);
    if (existing) return existing;
    const member = memberByName.get(key);
    const displayName = member?.name ?? clean;
    const outcome = classifySingleWorkerOutcome(
      displayName,
      member,
      swarm.messages,
      activeStallTarget,
      swarm.phase,
    );
    const taskLine = swarm.plan?.tasks?.[displayName] ?? swarm.plan?.tasks?.[clean];
    const latestSeq = latestSeqByWorker.get(key);
    const entry: DerivedWorkerOutcome = {
      name: displayName,
      outcome,
      member,
      ...(latestSeq ? { latestSeq } : {}),
      ...(taskLine ? { taskLine } : {}),
    };
    workerOutcomes.set(key, entry);
    return entry;
  };

  // Seed all non-coordinator, non-monitor members
  const workerMembers = swarm.members.filter((m) => m.role !== "coordinator" && m.role !== "monitor");
  for (const m of workerMembers) {
    ensureWorkerOutcome(m.name);
  }

  const threads: DerivedSwarmThread[] = [];
  const assignedKeys = new Set<string>();

  if (swarm.plan?.threads && swarm.plan.threads.length > 0) {
    for (const th of swarm.plan.threads) {
      const thWorkers: DerivedWorkerOutcome[] = [];
      for (const taskKey of th.tasks) {
        const w = ensureWorkerOutcome(taskKey);
        assignedKeys.add(w.name.toLowerCase());
        thWorkers.push(w);
      }
      const doneCount = thWorkers.filter((w) => w.outcome === "done").length;
      const stoppedCount = thWorkers.filter((w) => w.outcome === "stopped").length;
      const blockedCount = thWorkers.filter((w) => w.outcome === "blocked").length;
      const latestSeq = thWorkers.reduce<number | undefined>(
        (max, w) => (w.latestSeq && (!max || w.latestSeq > max) ? w.latestSeq : max),
        undefined,
      );
      threads.push({
        id: th.id,
        title: th.title,
        ...(th.goal ? { goal: th.goal } : {}),
        status: aggregateThreadStatus(thWorkers.map((w) => w.outcome)),
        workers: thWorkers,
        doneCount,
        stoppedCount,
        blockedCount,
        totalCount: thWorkers.length,
        ...(latestSeq ? { latestSeq } : {}),
      });
    }

    // Any live workers not listed in plan.threads still appear in a clean ungrouped workstream
    const unassigned = workerMembers
      .filter((m) => !assignedKeys.has(m.name.toLowerCase()))
      .map((m) => ensureWorkerOutcome(m.name));
    if (unassigned.length > 0) {
      const doneCount = unassigned.filter((w) => w.outcome === "done").length;
      const stoppedCount = unassigned.filter((w) => w.outcome === "stopped").length;
      const blockedCount = unassigned.filter((w) => w.outcome === "blocked").length;
      const latestSeq = unassigned.reduce<number | undefined>(
        (max, w) => (w.latestSeq && (!max || w.latestSeq > max) ? w.latestSeq : max),
        undefined,
      );
      threads.push({
        id: "other-workstreams",
        title: "Additional workers",
        status: aggregateThreadStatus(unassigned.map((w) => w.outcome)),
        workers: unassigned,
        doneCount,
        stoppedCount,
        blockedCount,
        totalCount: unassigned.length,
        ...(latestSeq ? { latestSeq } : {}),
      });
    }
  } else {
    // No plan.threads: group top-level workers with their addedBy helpers
    const topWorkers = workerMembers.filter(
      (m) => !m.addedBy || m.addedBy === "coordinator",
    );
    const helpersByParent = new Map<string, SwarmMember[]>();
    for (const m of workerMembers) {
      if (m.addedBy && m.addedBy !== "coordinator") {
        const key = m.addedBy.toLowerCase();
        const arr = helpersByParent.get(key) ?? [];
        arr.push(m);
        helpersByParent.set(key, arr);
      }
    }
    const grouped = topWorkers.length > 0 ? topWorkers : workerMembers;
    for (const root of grouped) {
      const family = [root, ...(helpersByParent.get(root.name.toLowerCase()) ?? [])];
      const outcomes = family.map((m) => ensureWorkerOutcome(m.name));
      const doneCount = outcomes.filter((w) => w.outcome === "done").length;
      const stoppedCount = outcomes.filter((w) => w.outcome === "stopped").length;
      const blockedCount = outcomes.filter((w) => w.outcome === "blocked").length;
      const latestSeq = outcomes.reduce<number | undefined>(
        (max, w) => (w.latestSeq && (!max || w.latestSeq > max) ? w.latestSeq : max),
        undefined,
      );
      threads.push({
        id: `worker-${root.name}`,
        title: root.name,
        ...(swarm.plan?.tasks?.[root.name] ? { goal: swarm.plan.tasks[root.name] } : {}),
        status: aggregateThreadStatus(outcomes.map((w) => w.outcome)),
        workers: outcomes,
        doneCount,
        stoppedCount,
        blockedCount,
        totalCount: outcomes.length,
        ...(latestSeq ? { latestSeq } : {}),
      });
    }
  }

  const allOutcomes = Array.from(workerOutcomes.values());
  const doneCount = allOutcomes.filter((w) => w.outcome === "done").length;
  const stoppedCount = allOutcomes.filter((w) => w.outcome === "stopped").length;
  const activeCount = allOutcomes.filter((w) => w.outcome === "active" || w.outcome === "review").length;
  const blockedCount = allOutcomes.filter((w) => w.outcome === "blocked").length;
  const totalCount = allOutcomes.length;
  const percent =
    totalCount > 0
      ? Math.round((doneCount / totalCount) * 100)
      : swarm.phase === "closed"
        ? 100
        : 0;

  return {
    goalTitle,
    goalLine,
    doneCount,
    stoppedCount,
    activeCount,
    blockedCount,
    totalCount,
    percent,
    threads,
    workerOutcomes,
  };
}

// =========================================================================
// Deterministic Hive & Mentions Graph Computation (supports Timeline Replay)
// =========================================================================

export interface AxialCoord {
  q: number;
  r: number;
}

const AXIAL_DIRS: readonly AxialCoord[] = [
  { q: 1, r: 0 },
  { q: 0, r: 1 },
  { q: -1, r: 1 },
  { q: -1, r: 0 },
  { q: 0, r: -1 },
  { q: 1, r: -1 },
];

/** Deterministic axial-spiral hex coordinate generator (`index = 0` is center `(0, 0)`). */
export function hexAxialSpiral(index: number): AxialCoord {
  if (index <= 0) return { q: 0, r: 0 };
  let ring = 1;
  let remaining = index - 1;
  while (remaining >= ring * 6) {
    remaining -= ring * 6;
    ring++;
  }
  // Start at top-left corner of ring and walk 6 edges
  let q = ring * AXIAL_DIRS[4]!.q;
  let r = ring * AXIAL_DIRS[4]!.r;
  let stepsLeft = remaining;
  for (let side = 0; side < 6 && stepsLeft > 0; side++) {
    const stepCount = Math.min(ring, stepsLeft);
    q += AXIAL_DIRS[side]!.q * stepCount;
    r += AXIAL_DIRS[side]!.r * stepCount;
    stepsLeft -= stepCount;
  }
  return { q, r };
}

/** Flat-top axial hex to Cartesian pixel coordinates. */
export function axialToPixel(coord: AxialCoord, hexRadius: number): { x: number; y: number } {
  const x = hexRadius * (1.5 * coord.q);
  const y = hexRadius * ((Math.sqrt(3) / 2) * coord.q + Math.sqrt(3) * coord.r);
  return { x, y };
}

export function flatTopHexPoints(cx: number, cy: number, radius: number): string {
  const pts: string[] = [];
  for (let i = 0; i < 6; i++) {
    const angle = (Math.PI / 180) * (60 * i);
    const px = cx + radius * Math.cos(angle);
    const py = cy + radius * Math.sin(angle);
    pts.push(`${px.toFixed(1)},${py.toFixed(1)}`);
  }
  return pts.join(" ");
}

export interface HiveCellWorkerMarker {
  name: string;
  state: DerivedWorkstreamStatus;
  toneVar: SwarmAuthorToneVar;
  bgActive: boolean;
}

export interface HiveCellNode {
  id: string;
  title: string;
  goal?: string;
  isCoordinator: boolean;
  q: number;
  r: number;
  x: number;
  y: number;
  status: DerivedWorkstreamStatus;
  completionRatio: number;
  doneCount: number;
  stoppedCount: number;
  blockedCount: number;
  totalCount: number;
  workers: HiveCellWorkerMarker[];
  latestSeq?: number;
  toneVar: SwarmAuthorToneVar;
}

export interface HiveWaitArrow {
  fromCellId: string;
  toCellId: string;
  fromAgent: string;
  toAgent: string;
  seq: number;
}

export interface MentionGraphNode {
  name: string;
  role: SwarmMember["role"];
  x: number;
  y: number;
  toneVar: SwarmAuthorToneVar;
  status: DerivedWorkstreamStatus;
  sentCount: number;
  receivedCount: number;
  postCount: number;
  lastSeq?: number;
  isLatestAuthor: boolean;
  isLatestTarget: boolean;
}

export interface MentionGraphEdge {
  id: string;
  from: string;
  to: string;
  weight: number;
  lastSeq: number;
  isLatest: boolean;
}

export interface SwarmGraphSnapshot {
  upToSeq: number;
  isLive: boolean;
  hiveCells: HiveCellNode[];
  hiveWaitArrows: HiveWaitArrow[];
  mentionNodes: MentionGraphNode[];
  mentionEdges: MentionGraphEdge[];
  latestMessage?: {
    seq: number;
    agent: string;
    kind: ClassifiedBoardKind;
    preview: string;
    targets: string[];
  };
}

function resolveMentionTargets(
  mention: string,
  sender: string,
  allNames: readonly string[],
): string[] {
  const clean = mention.replace(/^@/, "").trim().toLowerCase();
  if (!clean || clean.startsWith("#")) return [];
  if (clean === "all") {
    return allNames.filter((n) => n.toLowerCase() !== sender.toLowerCase() && n.toLowerCase() !== "monitor");
  }
  const exact = allNames.find((n) => n.toLowerCase() === clean);
  if (exact) return [exact];
  // Group prefix mention: `@qa` matches `qa-1`, `qa-2` (NOT `qa-tools`)
  const prefixRe = new RegExp(`^${clean.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}-\\d+$`, "i");
  return allNames.filter((n) => prefixRe.test(n));
}

/**
 * Reconstructs Hive hex cells & Mentions directed graph deterministically from
 * the Swarm board log at any sequence number `upToSeq`.
 */
export function buildGraphSnapshotAtSeq(
  swarm: SwarmStateSnapshot,
  upToSeq: number,
  hexRadius = 52,
): SwarmGraphSnapshot {
  const effectiveSeq = Math.max(0, Math.min(swarm.headSeq, Math.floor(upToSeq)));
  const isLive = effectiveSeq >= swarm.headSeq;
  const visibleMsgs = swarm.messages.filter(
    (m) => m.seq <= effectiveSeq && m.kind !== "control",
  );

  // Determine member universe
  const memberByLower = new Map<string, SwarmMember>();
  for (const m of swarm.members) {
    memberByLower.set(m.name.toLowerCase(), m);
  }
  const allNamesSet = new Set<string>(["coordinator"]);
  for (const m of swarm.members) {
    if (m.role !== "monitor") allNamesSet.add(m.name);
  }
  for (const msg of visibleMsgs) {
    if (msg.agent.toLowerCase() !== "monitor") allNamesSet.add(msg.agent);
  }
  const allNames = Array.from(allNamesSet);

  // Track per-agent historical state up to effectiveSeq
  const seenAgents = new Set<string>(["coordinator"]);
  const lastPostSeqByAgent = new Map<string, number>();
  const postCountByAgent = new Map<string, number>();
  const lastMentionedSeqByAgent = new Map<string, number>();
  const doneAtSeqByAgent = new Map<string, number>();
  const stallTargetSeq = new Map<string, number>();
  const lastOutgoingMentionByAgent = new Map<string, { target: string; seq: number }>();

  const edgeMap = new Map<string, MentionGraphEdge>();
  const sentCounts = new Map<string, number>();
  const recvCounts = new Map<string, number>();

  const mentionUniverse = buildSwarmMentionUniverse(swarm);
  let latestMsg: SwarmBoardMessage | undefined;
  let latestTargets: string[] = [];

  for (const msg of visibleMsgs) {
    latestMsg = msg;
    const senderLower = msg.agent.toLowerCase();
    seenAgents.add(msg.agent);
    lastPostSeqByAgent.set(senderLower, msg.seq);
    postCountByAgent.set(senderLower, (postCountByAgent.get(senderLower) ?? 0) + 1);

    const kind = classifyBoardMessage(msg);
    if (kind === "done") {
      doneAtSeqByAgent.set(senderLower, msg.seq);
    }

    const rawMentions = extractSwarmMentions(msg.text, mentionUniverse);
    const resolvedTargets: string[] = [];
    for (const rawM of rawMentions) {
      for (const target of resolveMentionTargets(rawM, msg.agent, allNames)) {
        if (!resolvedTargets.includes(target)) resolvedTargets.push(target);
      }
    }
    latestTargets = resolvedTargets;

    for (const target of resolvedTargets) {
      const targetLower = target.toLowerCase();
      seenAgents.add(target);
      lastMentionedSeqByAgent.set(targetLower, msg.seq);
      if (kind === "stall") {
        stallTargetSeq.set(targetLower, msg.seq);
      }
      if (senderLower !== targetLower) {
        lastOutgoingMentionByAgent.set(senderLower, { target, seq: msg.seq });
        const edgeId = `${senderLower}->${targetLower}`;
        const prev = edgeMap.get(edgeId);
        if (prev) {
          prev.weight += 1;
          prev.lastSeq = msg.seq;
        } else {
          edgeMap.set(edgeId, {
            id: edgeId,
            from: memberByLower.get(senderLower)?.name ?? msg.agent,
            to: memberByLower.get(targetLower)?.name ?? target,
            weight: 1,
            lastSeq: msg.seq,
            isLatest: false,
          });
        }
        sentCounts.set(senderLower, (sentCounts.get(senderLower) ?? 0) + 1);
        recvCounts.set(targetLower, (recvCounts.get(targetLower) ?? 0) + 1);
      }
    }
  }

  // Mark edges from latestMsg as latest for subtle live pulse
  if (latestMsg) {
    const latestFromLower = latestMsg.agent.toLowerCase();
    for (const edge of edgeMap.values()) {
      if (edge.lastSeq === latestMsg.seq && edge.from.toLowerCase() === latestFromLower) {
        edge.isLatest = true;
      }
    }
  }

  // Build synthetic snapshot sliced at effectiveSeq to derive progress/threads cleanly
  const slicedSnapshot: SwarmStateSnapshot = isLive
    ? swarm
    : {
        ...swarm,
        headSeq: effectiveSeq,
        messages: visibleMsgs,
        phase: "open",
        stallBanner:
          swarm.stallBanner && swarm.stallBanner.seq <= effectiveSeq
            ? swarm.stallBanner
            : null,
        members: swarm.members.map((m) => {
          const lower = m.name.toLowerCase();
          if (doneAtSeqByAgent.has(lower)) {
            return { ...m, runState: "waiting", killed: false, activeBgCount: 0, lastError: undefined, hasPendingApproval: false };
          }
          const lastM = lastMentionedSeqByAgent.get(lower) ?? 0;
          const lastP = lastPostSeqByAgent.get(lower) ?? 0;
          const inferredState: SwarmRunState =
            lastM > lastP ? "working" : seenAgents.has(m.name) ? "waiting" : "waiting";
          return {
            ...m,
            runState: inferredState,
            killed: false,
            activeBgCount: 0,
            lastError: undefined,
            hasPendingApproval: false,
          };
        }),
      };

  const progress = deriveSwarmProgress(slicedSnapshot);

  // Build Hive cells: Coordinator at (0,0), followed by threads on axial spiral
  const hiveCells: HiveCellNode[] = [];
  const workerToCellId = new Map<string, string>();
  workerToCellId.set("coordinator", "coordinator");

  const slicedCoord = slicedSnapshot.members.find((m) => m.name.toLowerCase() === "coordinator");
  const coordActiveAtReplay =
    !isLive &&
    (latestMsg?.agent.toLowerCase() === "coordinator" ||
      latestTargets.some((t) => t.toLowerCase() === "coordinator"));
  const coordStatus: DerivedWorkstreamStatus =
    isLive && swarm.phase === "closed"
      ? "done"
      : slicedSnapshot.stallBanner && !slicedSnapshot.stallBanner.resolved
        ? "blocked"
        : slicedCoord?.runState === "working" || coordActiveAtReplay
          ? "active"
          : "waiting";

  hiveCells.push({
    id: "coordinator",
    title: "Coordinator",
    goal: progress.goalTitle,
    isCoordinator: true,
    q: 0,
    r: 0,
    x: 0,
    y: 0,
    status: coordStatus,
    completionRatio: progress.totalCount > 0 ? progress.doneCount / progress.totalCount : progress.percent / 100,
    doneCount: progress.doneCount,
    stoppedCount: progress.stoppedCount,
    blockedCount: progress.blockedCount,
    totalCount: progress.totalCount,
    workers: [
      {
        name: "coordinator",
        state: coordStatus,
        toneVar: "--accent",
        bgActive: false,
      },
    ],
    latestSeq: lastPostSeqByAgent.get("coordinator"),
    toneVar: "--accent",
  });

  for (let i = 0; i < progress.threads.length; i++) {
    const th = progress.threads[i]!;
    const coord = hexAxialSpiral(i + 1);
    const pos = axialToPixel(coord, hexRadius * 1.18);
    const cellWorkers: HiveCellWorkerMarker[] = th.workers.map((w) => {
      workerToCellId.set(w.name.toLowerCase(), th.id);
      return {
        name: w.name,
        state: w.outcome,
        toneVar: authorToneVar(w.name),
        bgActive: Boolean(isLive && w.member && !w.member.killed && (w.member.activeBgCount ?? 0) > 0),
      };
    });
    const ratio = th.totalCount > 0 ? th.doneCount / th.totalCount : 0;
    const primaryTone = cellWorkers[0]?.toneVar ?? authorToneVar(th.title);
    hiveCells.push({
      id: th.id,
      title: th.title,
      ...(th.goal ? { goal: th.goal } : {}),
      isCoordinator: false,
      q: coord.q,
      r: coord.r,
      x: pos.x,
      y: pos.y,
      status: th.status,
      completionRatio: ratio,
      doneCount: th.doneCount,
      stoppedCount: th.stoppedCount,
      blockedCount: th.blockedCount,
      totalCount: th.totalCount,
      workers: cellWorkers,
      ...(th.latestSeq ? { latestSeq: th.latestSeq } : {}),
      toneVar: primaryTone,
    });
  }

  // Wait dashed arrows: workers waiting on another cell's worker after mentioning them
  const hiveWaitArrows: HiveWaitArrow[] = [];
  const seenArrows = new Set<string>();
  for (const [senderLower, out] of lastOutgoingMentionByAgent.entries()) {
    const senderOutcome = progress.workerOutcomes.get(senderLower);
    const senderDone = senderOutcome?.outcome === "done";
    if (senderDone && senderLower !== "coordinator") continue;
    const targetLower = out.target.toLowerCase();
    const targetPost = lastPostSeqByAgent.get(targetLower) ?? 0;
    if (targetPost > out.seq) continue; // already answered!
    const fromCell = workerToCellId.get(senderLower);
    const toCell = workerToCellId.get(targetLower);
    if (!fromCell || !toCell || fromCell === toCell) continue;
    const arrowKey = `${fromCell}->${toCell}`;
    if (seenArrows.has(arrowKey)) continue;
    seenArrows.add(arrowKey);
    hiveWaitArrows.push({
      fromCellId: fromCell,
      toCellId: toCell,
      fromAgent: memberByLower.get(senderLower)?.name ?? senderLower,
      toAgent: out.target,
      seq: out.seq,
    });
  }

  // Build Mentions Graph Nodes (Coordinator at center, non-monitor workers on a clean ring)
  const mentionNodes: MentionGraphNode[] = [];
  const workerNodeNames = allNames.filter(
    (n) => n.toLowerCase() !== "coordinator" && n.toLowerCase() !== "monitor",
  );
  const latestAuthorLower = latestMsg?.agent.toLowerCase() ?? "";
  const latestTargetsLower = new Set(latestTargets.map((t) => t.toLowerCase()));

  mentionNodes.push({
    name: "coordinator",
    role: "coordinator",
    x: 0,
    y: 0,
    toneVar: "--accent",
    status: coordStatus,
    sentCount: sentCounts.get("coordinator") ?? 0,
    receivedCount: recvCounts.get("coordinator") ?? 0,
    postCount: postCountByAgent.get("coordinator") ?? 0,
    lastSeq: lastPostSeqByAgent.get("coordinator"),
    isLatestAuthor: latestAuthorLower === "coordinator",
    isLatestTarget: latestTargetsLower.has("coordinator"),
  });

  const ringRadius = workerNodeNames.length <= 4 ? 124 : workerNodeNames.length <= 7 ? 142 : 160;
  for (let i = 0; i < workerNodeNames.length; i++) {
    const name = workerNodeNames[i]!;
    const lower = name.toLowerCase();
    const angle = -Math.PI / 2 + (2 * Math.PI * i) / Math.max(1, workerNodeNames.length);
    const member = memberByLower.get(lower);
    const outcome = progress.workerOutcomes.get(lower)?.outcome ?? "active";
    mentionNodes.push({
      name: member?.name ?? name,
      role: member?.role ?? "worker",
      x: Math.cos(angle) * ringRadius,
      y: Math.sin(angle) * ringRadius,
      toneVar: authorToneVar(name),
      status: outcome,
      sentCount: sentCounts.get(lower) ?? 0,
      receivedCount: recvCounts.get(lower) ?? 0,
      postCount: postCountByAgent.get(lower) ?? 0,
      lastSeq: lastPostSeqByAgent.get(lower),
      isLatestAuthor: latestAuthorLower === lower,
      isLatestTarget: latestTargetsLower.has(lower),
    });
  }

  return {
    upToSeq: effectiveSeq,
    isLive,
    hiveCells,
    hiveWaitArrows,
    mentionNodes,
    mentionEdges: Array.from(edgeMap.values()).sort((a, b) => b.weight - a.weight || b.lastSeq - a.lastSeq),
    ...(latestMsg
      ? (() => {
          const latestKind = classifyBoardMessage(latestMsg);
          const parsed = parseBoardMessageBody(latestMsg.text, latestKind);
          const cleanPreview =
            parsed.text.replace(/\s+/g, " ").trim() ||
            parsed.screenshots[0]?.caption ||
            "Shared screenshot";
          return {
            latestMessage: {
              seq: latestMsg.seq,
              agent: latestMsg.agent,
              kind: latestKind,
              preview: cleanPreview.slice(0, 110),
              targets: latestTargets,
            },
          };
        })()
      : {}),
  };
}

// =========================================================================
// Swarm Tool Card Parsers (Transcript ToolSwarmBodies)
// =========================================================================

function scalarStr(val: unknown): string {
  if (typeof val === "string") return val.trim();
  if (typeof val === "number" && Number.isFinite(val)) return String(val);
  return "";
}

function tryJson(raw: string): Record<string, unknown> | null {
  const t = (raw || "").trim();
  if (!t.startsWith("{")) return null;
  try {
    const parsed = JSON.parse(t);
    return parsed && typeof parsed === "object" && !Array.isArray(parsed)
      ? (parsed as Record<string, unknown>)
      : null;
  } catch {
    return null;
  }
}

export interface SwarmToolCardView {
  action: string;
  title?: string;
  name?: string;
  names: string[];
  model?: string;
  workspace?: SwarmWorkspaceMode;
  fork?: string;
  brief?: string;
  summary?: string;
  error?: string;
}

export function parseSwarmToolView(
  args: Record<string, unknown>,
  rawOutput: string,
  details: unknown,
  isError: boolean,
): SwarmToolCardView {
  const det = (details && typeof details === "object" ? details : tryJson(rawOutput)) as
    | Record<string, unknown>
    | null;
  const action = scalarStr(args.action ?? det?.action) || "status";
  const title = scalarStr(args.title ?? det?.title) || undefined;
  const name = scalarStr(args.name ?? det?.name) || undefined;
  const names: string[] = [];
  if (Array.isArray(det?.names)) {
    for (const n of det.names) {
      const s = scalarStr(n);
      if (s) names.push(s);
    }
  } else if (name) {
    const count = Number(args.n);
    const tasks = Array.isArray(args.tasks) ? args.tasks : [];
    const total = tasks.length > 0 ? tasks.length : Number.isFinite(count) && count > 1 ? Math.floor(count) : 1;
    if (action === "add" && total > 1) {
      for (let i = 1; i <= total; i++) names.push(`${name}-${i}`);
    } else {
      names.push(name);
    }
  }
  const model = scalarStr(args.model ?? det?.model) || undefined;
  const rawWs = scalarStr(args.workspace ?? det?.workspace).toLowerCase();
  const workspace: SwarmWorkspaceMode | undefined =
    rawWs === "share" || rawWs === "branch" || rawWs === "inherit" ? rawWs : undefined;
  const fork = scalarStr(args.fork ?? det?.fork) || undefined;
  const brief = scalarStr(args.brief) || undefined;
  const cleanOut = (rawOutput || "").trim();
  const error = isError ? cleanOut || "Swarm action failed" : undefined;
  const summary = !error && cleanOut && !cleanOut.startsWith("{") ? cleanOut : undefined;
  return {
    action,
    ...(title ? { title } : {}),
    ...(name ? { name } : {}),
    names,
    ...(model ? { model } : {}),
    ...(workspace ? { workspace } : {}),
    ...(fork ? { fork } : {}),
    ...(brief ? { brief } : {}),
    ...(summary ? { summary } : {}),
    ...(error ? { error } : {}),
  };
}

export interface PostMessageToolCardView {
  seq?: number;
  channel?: string;
  text: string;
  mentions: string[];
  kind: ClassifiedBoardKind;
  error?: string;
}

export function parsePostMessageView(
  args: Record<string, unknown>,
  rawOutput: string,
  details: unknown,
  isError: boolean,
  mentionUniverse?: SwarmMentionUniverse,
): PostMessageToolCardView {
  const det = (details && typeof details === "object" ? details : tryJson(rawOutput)) as
    | Record<string, unknown>
    | null;
  const text = scalarStr(args.text ?? det?.text);
  const channel = scalarStr(args.channel ?? det?.channel) || undefined;
  let seq = toFiniteInt(det?.seq, 0);
  if (!seq && rawOutput) {
    const m = /#(\d+)/.exec(rawOutput);
    if (m) seq = Number(m[1]);
  }
  const mentions = extractSwarmMentions(text, mentionUniverse);
  const kind: ClassifiedBoardKind = STALL_TAG_RE.test(text)
    ? "stall"
    : DONE_TAG_RE.test(text)
      ? "done"
      : "post";
  const error = isError ? (rawOutput || "").trim() || "Could not post message" : undefined;
  return {
    ...(seq > 0 ? { seq } : {}),
    ...(channel ? { channel } : {}),
    text,
    mentions,
    kind,
    ...(error ? { error } : {}),
  };
}

export interface ReadBoardPreviewRow {
  seq: number;
  agent: string;
  text: string;
}

export interface ReadBoardToolCardView {
  mode: "status" | "seqs" | "since" | "recent";
  since?: number;
  seqs?: number[];
  head?: number;
  count: number;
  rows: ReadBoardPreviewRow[];
  rawSummary?: string;
  error?: string;
}

export function parseReadBoardView(
  args: Record<string, unknown>,
  rawOutput: string,
  details: unknown,
  isError: boolean,
): ReadBoardToolCardView {
  const det = (details && typeof details === "object" ? details : tryJson(rawOutput)) as
    | Record<string, unknown>
    | null;
  const isStatus = Boolean(args.status);
  const seqs = Array.isArray(args.seqs)
    ? args.seqs.map((n) => toFiniteInt(n, 0)).filter((n) => n > 0)
    : undefined;
  const since = args.since !== undefined ? Math.max(0, toFiniteInt(args.since, 0)) : undefined;
  const mode: ReadBoardToolCardView["mode"] = isStatus
    ? "status"
    : seqs && seqs.length > 0
      ? "seqs"
      : since !== undefined
        ? "since"
        : "recent";

  const rows: ReadBoardPreviewRow[] = [];
  if (Array.isArray(det?.messages)) {
    for (const item of det.messages.slice(-5)) {
      if (!item || typeof item !== "object") continue;
      const m = item as Record<string, unknown>;
      const s = toFiniteInt(m.seq, 0);
      if (s > 0) {
        rows.push({
          seq: s,
          agent: scalarStr(m.agent) || "agent",
          text: scalarStr(m.text),
        });
      }
    }
  }
  const head = toFiniteInt(det?.head ?? det?.headSeq, 0) || undefined;
  const count = Array.isArray(det?.messages) ? det.messages.length : rows.length;
  const cleanOut = (rawOutput || "").trim();
  const error = isError ? cleanOut || "Could not read board" : undefined;
  const rawSummary = !error && rows.length === 0 && cleanOut && !cleanOut.startsWith("{") ? cleanOut : undefined;
  return {
    mode,
    ...(since !== undefined ? { since } : {}),
    ...(seqs && seqs.length > 0 ? { seqs } : {}),
    ...(head ? { head } : {}),
    count,
    rows,
    ...(rawSummary ? { rawSummary } : {}),
    ...(error ? { error } : {}),
  };
}

export interface SwarmWaitToolCardView {
  since: number;
  mentionsOnly: boolean;
  note?: string;
  error?: string;
}

export function parseSwarmWaitView(
  args: Record<string, unknown>,
  rawOutput: string,
  details: unknown,
  isError: boolean,
): SwarmWaitToolCardView {
  const det = (details && typeof details === "object" ? details : tryJson(rawOutput)) as
    | Record<string, unknown>
    | null;
  const since = Math.max(0, toFiniteInt(args.since ?? det?.since, 0));
  const mentionsOnly = args.mentions_only === false || args.mentionsOnly === false ? false : true;
  const cleanOut = (rawOutput || "").trim();
  const error = isError ? cleanOut || "Wait failed" : undefined;
  const note = !error && cleanOut && !cleanOut.startsWith("{") ? cleanOut : undefined;
  return {
    since,
    mentionsOnly,
    ...(note ? { note } : {}),
    ...(error ? { error } : {}),
  };
}

export interface SwarmPlanToolCardView {
  goalTitle?: string;
  goalLine?: string;
  threadTitles: string[];
  taskCount: number;
  error?: string;
}

export function parseSwarmPlanView(
  args: Record<string, unknown>,
  rawOutput: string,
  details: unknown,
  isError: boolean,
): SwarmPlanToolCardView {
  const det = (details && typeof details === "object" ? details : tryJson(rawOutput)) as
    | Record<string, unknown>
    | null;
  const src = (det?.plan && typeof det.plan === "object" ? det.plan : args) as Record<string, unknown>;
  const goalObj = src.goal && typeof src.goal === "object" ? (src.goal as Record<string, unknown>) : null;
  const goalTitle = scalarStr(goalObj?.title ?? src.title) || undefined;
  const goalLine = scalarStr(goalObj?.line ?? src.line) || undefined;
  const threadTitles: string[] = [];
  if (Array.isArray(src.threads)) {
    for (const item of src.threads) {
      if (item && typeof item === "object") {
        const t = scalarStr((item as Record<string, unknown>).title ?? (item as Record<string, unknown>).id);
        if (t) threadTitles.push(t);
      }
    }
  }
  const taskCount =
    src.tasks && typeof src.tasks === "object" && !Array.isArray(src.tasks)
      ? Object.keys(src.tasks as Record<string, unknown>).length
      : 0;
  const error = isError ? (rawOutput || "").trim() || "Could not update Swarm plan" : undefined;
  return {
    ...(goalTitle ? { goalTitle } : {}),
    ...(goalLine ? { goalLine } : {}),
    threadTitles,
    taskCount,
    ...(error ? { error } : {}),
  };
}
