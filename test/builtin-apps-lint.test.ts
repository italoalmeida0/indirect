import { describe, expect, test } from "bun:test";
import { existsSync, readdirSync, readFileSync, statSync } from "node:fs";
import path from "node:path";

import {
  APP_ONLY_LIB_FILES,
  APP_ONLY_MODULE_FILES,
  GEN_UI_LIB_FILES,
  LIB_MODULE_FILES,
  readVendorFile,
  referencedLibModules,
  vendorFileVersion,
} from "../server/routes/gen-ui-libs";
import { handleAppsRoute } from "../server/routes/apps";
import { handleGenUiRoute } from "../server/routes/gen-ui";
import { bundleAppFrontend, runAppFrontendLint } from "../server/routes/apps-bundle";
import { ensureObscuraBrowser } from "../server/routes/obscura";
import { sanitizeModelModule } from "../web/src/indirect-code/components/generative-ui/model-code";
import {
  BashIsIncomplete,
  HistoryController,
  ShellAddon,
  visualWidth,
  type Disposable,
  type TerminalLike,
} from "../indirect-code-daemon/packages/apps/builtin_apps/terminal/frontend/lib/shell-addon";

const BUILTIN_APPS_ROOT = path.resolve("indirect-code-daemon/packages/apps/builtin_apps");

const EXTENDED_PICTOGRAPHIC_RE = /\p{Extended_Pictographic}/u;

function hasForbiddenIconChar(text: string): boolean {
  if (EXTENDED_PICTOGRAPHIC_RE.test(text)) return true;
  for (const ch of text) {
    const cp = ch.codePointAt(0);
    if (cp === undefined) continue;
    if (
      cp === 0x200d ||
      cp === 0x203c ||
      cp === 0x2049 ||
      cp === 0x20e3 ||
      (cp >= 0x2600 && cp <= 0x27bf) ||
      (cp >= 0xfe00 && cp <= 0xfe0f) ||
      (cp >= 0x1f000 && cp <= 0x1faff) ||
      (cp >= 0xe0000 && cp <= 0xe007f) ||
      (cp >= 0xe0100 && cp <= 0xe01ef)
    ) {
      return true;
    }
  }
  return false;
}

function collectFrontendFiles(appDir: string): Record<string, string> {
  const frontendRoot = path.join(appDir, "frontend");
  const files: Record<string, string> = {};
  const walk = (dir: string) => {
    for (const entry of readdirSync(dir)) {
      const full = path.join(dir, entry);
      const st = statSync(full);
      if (st.isDirectory()) {
        walk(full);
      } else if (st.isFile()) {
        const rel = path.relative(appDir, full).replace(/\\/g, "/");
        files[rel] = readFileSync(full, "utf8");
      }
    }
  };
  if (existsSync(frontendRoot)) walk(frontendRoot);
  return files;
}

function assertValidAppleIconSvg(svg: string): void {
  const trimmed = svg.trim();
  expect(trimmed.startsWith("<svg")).toBe(true);
  expect(trimmed.endsWith("</svg>")).toBe(true);
  expect(trimmed).toContain('viewBox="0 0 128 128"');
  expect(Buffer.byteLength(trimmed, "utf8")).toBeLessThanOrEqual(20 * 1024);
  expect(hasForbiddenIconChar(trimmed)).toBe(false);
  expect(trimmed).not.toMatch(/<\s*(?:text|tspan|script|foreignObject|iframe|object|embed|style|a)\b/i);
  expect(trimmed).not.toMatch(/\bon[a-z]+\s*=/i);
  expect(trimmed).not.toMatch(/javascript:|vbscript:|data:|expression\s*\(/i);
  // Only xmlns URLs may contain http(s)://
  const withoutXmlns = trimmed.replace(/\bxmlns(?::xlink)?="http:\/\/www\.w3\.org\/[^"]*"/g, "");
  expect(withoutXmlns).not.toMatch(/https?:\/\//i);
}

/* ---------------- 1. Vendored @xterm/xterm Personal Apps boundary ---------------- */

describe("offline @xterm/xterm bundle is strictly Personal Apps only", () => {
  const XTERM_SPECS = [
    "@xterm/xterm",
    "xterm",
    "@xterm/addon-fit",
    "@xterm/addon-serialize",
    "@xterm/addon-unicode11",
  ];

  test("APP_ONLY_LIB_FILES isolates xterm from GEN_UI_LIB_FILES and serves xterm.js exclusively via /apps/lib/", async () => {
    for (const spec of XTERM_SPECS) {
      expect(APP_ONLY_LIB_FILES[spec]).toBe("xterm.js");
      expect(GEN_UI_LIB_FILES[spec]).toBeUndefined();
    }
    expect(LIB_MODULE_FILES.has("xterm.js")).toBe(false);
    expect(APP_ONLY_MODULE_FILES.has("xterm.js")).toBe(true);

    // referencedLibModules must exclude app-only libs by default (Talk widget Obscura lint)
    // and include them ONLY when { includeAppOnly: true } is passed (Personal Apps lint).
    const defaultRefs = referencedLibModules('import { Terminal } from "@xterm/xterm"');
    expect(Array.from(defaultRefs.values())).toEqual([]);

    const appRefs = referencedLibModules('import { Terminal, FitAddon } from "@xterm/xterm";', {
      includeAppOnly: true,
    });
    expect(appRefs.get("@xterm/xterm")).toBe("xterm.js");
    expect(Array.from(appRefs.values())).toContain("xterm.js");

    const vendorSrc = readVendorFile("xterm.js");
    expect(vendorSrc).toBeTruthy();
    expect(vendorSrc!).toContain("globalThis.XTerm");
    expect(vendorSrc!).toContain(".xterm-viewport");
    expect(vendorFileVersion("xterm.js")).toMatch(/^[0-9a-f]{8}$/);

    // Strictly isolated from Talk widgets endpoint (/gen-ui/lib/xterm.js -> 404)
    const genUiUrl = new URL("http://gw.test/api/indirect-code/gen-ui/lib/xterm.js");
    const genUiRes = await handleGenUiRoute(genUiUrl.pathname, new Request(genUiUrl.toString()), genUiUrl);
    expect(genUiRes).toBeTruthy();
    expect(genUiRes!.status).toBe(404);

    // Served exclusively from Personal Apps lib endpoint (/apps/lib/xterm.js -> 200)
    const appsUrl = new URL("http://gw.test/api/indirect-code/apps/lib/xterm.js");
    const appsRes = await handleAppsRoute(appsUrl.pathname, new Request(appsUrl.toString()), appsUrl);
    expect(appsRes).toBeTruthy();
    expect(appsRes!.status).toBe(200);
    expect(appsRes!.headers.get("content-type")).toContain("text/javascript");
    expect(appsRes!.headers.get("cache-control")).toContain("immutable");
    expect(appsRes!.headers.get("x-content-type-options")).toBe("nosniff");
    const body = await appsRes!.text();
    expect(body).toContain("Terminal");
    expect(body).toContain("FitAddon");
    expect(body).toContain("SerializeAddon");
    expect(body).toContain("Unicode11Addon");
  });

  test("Talk widgets strictly reject all @xterm/xterm specifiers while Personal Apps allow them", () => {
    for (const spec of XTERM_SPECS) {
      const code = `import { Terminal } from ${JSON.stringify(spec)};\nexport default function App() { return Terminal; }`;
      const talkRes = sanitizeModelModule(code);
      expect(talkRes.ok).toBe(false);
      if (!talkRes.ok) {
        expect(talkRes.error).toContain("unsupported import");
      }

      const appRes = sanitizeModelModule(code, { allowAppKit: true, allowEsmSh: false });
      expect(appRes.ok).toBe(true);
    }
  });
});

/* ---------------- 2. ShellAddon bug fixes & readline behavior ---------------- */

class FakeTerminal implements TerminalLike {
  cols: number;
  rows: number;
  written = "";
  element?: HTMLElement;
  private dataListeners: Array<(data: string) => void> = [];
  private resizeListeners: Array<(size: { cols: number; rows: number }) => void> = [];
  private selection = "";

  constructor(cols = 80, rows = 24) {
    this.cols = cols;
    this.rows = rows;
  }
  open(_container: HTMLElement): void {}
  write(data: string, callback?: () => void): void {
    this.written += data;
    if (callback) callback();
  }
  clear(): void {
    this.written = "";
  }
  reset(): void {
    this.written = "";
  }
  focus(): void {}
  paste(data: string): void {
    this.emitData(data);
  }
  hasSelection(): boolean {
    return this.selection.length > 0;
  }
  getSelection(): string {
    return this.selection;
  }
  clearSelection(): void {
    this.selection = "";
  }
  onData(listener: (data: string) => void): Disposable {
    this.dataListeners.push(listener);
    return {
      dispose: () => {
        this.dataListeners = this.dataListeners.filter((l) => l !== listener);
      },
    };
  }
  onResize(listener: (size: { cols: number; rows: number }) => void): Disposable {
    this.resizeListeners.push(listener);
    return {
      dispose: () => {
        this.resizeListeners = this.resizeListeners.filter((l) => l !== listener);
      },
    };
  }
  attachCustomKeyEventHandler(_handler: (event: KeyboardEvent) => boolean): void {}

  emitData(data: string): void {
    for (const l of [...this.dataListeners]) l(data);
  }
}

describe("ShellAddon fixed readline & multiline behavior", () => {
  test("visualWidth strips ANSI escapes and measures CJK double-width accurately", () => {
    expect(visualWidth("\x1b[32m~/projects\x1b[0m \x1b[90m$\x1b[0m ")).toBe(13);
    expect(visualWidth("hello")).toBe(5);
    expect(visualWidth("中文")).toBe(4);
    expect(visualWidth("a\u0301b")).toBe(2);
  });

  test("BashIsIncomplete handles comments across lines, trailing semicolons, quotes, pipes, and blocks", () => {
    expect(BashIsIncomplete("echo hi;")).toBe(false);
    expect(BashIsIncomplete("echo 'unclosed")).toBe(true);
    expect(BashIsIncomplete("echo a |")).toBe(true);
    expect(BashIsIncomplete("if true; then\n  # comment here\n  echo ok\nfi")).toBe(false);
    expect(BashIsIncomplete("if true; then\n  # comment here\n  echo ok")).toBe(true);
    expect(BashIsIncomplete("cat <<EOF\nhello\nEOF")).toBe(false);
    expect(BashIsIncomplete("cat <<EOF\nhello")).toBe(true);
  });

  test("HistoryController deduplicates consecutive commands and preserves draft on Up/Down", () => {
    const h = new HistoryController(5);
    h.push("ls");
    h.push("ls");
    h.push("pwd");
    expect(h.entries).toEqual(["ls", "pwd"]);
    expect(h.getPrevious("draft")).toBe("pwd");
    expect(h.getPrevious("draft")).toBe("ls");
    expect(h.getNext()).toBe("pwd");
    expect(h.getNext()).toBe("draft");
  });

  test("copyOnSelectRightClickPaste respects explicit false and printWide handles narrow terminals safely", async () => {
    const term = new FakeTerminal(6, 10);
    const shell = new ShellAddon({ copyOnSelectRightClickPaste: false });
    expect(shell.copyOnSelectRightClickPaste).toBe(false);
    shell.activate(term);
    // Item wider than cols (6) previously caused division by zero / infinite loop!
    await shell.printWide(["very-long-directory-name/", "another-long-name.ts"]);
    expect(term.written).toContain("very-long-directory-name/");
    expect(term.written).toContain("another-long-name.ts");
    shell.dispose();
  });

  test("async autocomplete omits trailing space on folders, ignores zero matches, and never double-prints PS1", async () => {
    const term = new FakeTerminal(80, 24);
    const shell = new ShellAddon({ maxAutocompleteEntries: 2 });
    shell.activate(term);

    shell.addAutocompleteHandler(async (line: string) => {
      if (line === "cd sr") return ["src/"];
      if (line === "cd nope") return [];
      if (line === "ls ") return ["alpha.txt", "beta.txt", "gamma.txt"];
      return [];
    });

    // 1. Directory completion: NO trailing space appended
    const p1 = shell.read("$ ");
    term.emitData("cd sr\t");
    await Bun.sleep(20);
    expect(shell.getInput()).toBe("cd src/");
    term.emitData("\r");
    expect(await p1).toBe("cd src/");

    // 2. Zero candidates: NO spurious space inserted
    const p2 = shell.read("$ ");
    term.emitData("cd nope\t");
    await Bun.sleep(20);
    expect(shell.getInput()).toBe("cd nope");
    term.emitData("\r");
    expect(await p2).toBe("cd nope");

    // 3. > maxAutocompleteEntries prompt works while active (no "Busy" rejection) and never double-prints PS1
    term.clear();
    const p3 = shell.read("$ ");
    term.emitData("ls \t");
    await Bun.sleep(20);
    expect(term.written).toContain("Display all 3 possibilities? (y or n)");
    term.clear();
    term.emitData("y");
    await Bun.sleep(20);
    expect(term.written).toContain("alpha.txt");
    expect(term.written).not.toContain("$ $ ");
    term.emitData("\r");
    expect(await p3).toBe("ls ");

    // 4. Multi-line CRLF paste queues cleanly without stalling
    const p4 = shell.read("$ ");
    term.emitData("echo one\r\necho two\r\n");
    expect(await p4).toBe("echo one");
    const p5 = shell.read("$ ");
    expect(await p5).toBe("echo two");

    // 5. Readline navigation & editing (Alt+B/F, Ctrl+Left/Right, Home/End, Ctrl+A/E/W/U/K, setInput)
    const p6 = shell.read("$ ");
    await shell.setInput("alpha beta gamma");
    expect(shell.getInput()).toBe("alpha beta gamma");
    // Ctrl+Left moves before "gamma", Ctrl+W deletes "beta "
    term.emitData("\x1b[1;5D\x17");
    await Bun.sleep(15);
    expect(shell.getInput()).toBe("alpha gamma");
    // Home + Alt+F moves after "alpha", Ctrl+K deletes " gamma"
    term.emitData("\x1b[H\x1bf\x0b");
    await Bun.sleep(15);
    expect(shell.getInput()).toBe("alpha");
    term.emitData("\r");
    expect(await p6).toBe("alpha");

    shell.dispose();
  });
});

/* ---------------- 3. Flagship Built-in Terminal App + Obscura Lint ---------------- */

describe("built-in Terminal Personal App", () => {
  const terminalDir = path.join(BUILTIN_APPS_ROOT, "terminal");

  test("manifest.json, icon.svg, styles.css, and frontend bundle pass all static & AST checks", () => {
    const manifestPath = path.join(terminalDir, "manifest.json");
    const iconPath = path.join(terminalDir, "icon.svg");
    const backendPath = path.join(terminalDir, "backend", "server.js");
    const stylesPath = path.join(terminalDir, "frontend", "styles.css");

    expect(existsSync(manifestPath)).toBe(true);
    expect(existsSync(iconPath)).toBe(true);
    expect(existsSync(backendPath)).toBe(true);
    expect(existsSync(stylesPath)).toBe(true);

    const manifest = JSON.parse(readFileSync(manifestPath, "utf8"));
    expect(manifest.schemaVersion).toBe(1);
    expect(manifest.id).toBe("terminal");
    expect(manifest.name).toBe("Terminal");
    expect(manifest.category).toBe("utilities");
    expect(manifest.accent).toBe("green");
    expect(manifest.icon).toBe("icon.svg");
    expect(manifest.frontend.entry).toBe("App.tsx");
    expect(manifest.backend.entry).toBe("server.js");
    expect(manifest.backend.mode).toBe("on-demand");
    expect(manifest.capabilities.shell).toBe(true);
    expect(manifest.capabilities.ai).toBe(true);
    expect(manifest.capabilities.storage).toBe(true);
    expect(manifest.capabilities.fs.mode).toBe("full-pc");

    assertValidAppleIconSvg(readFileSync(iconPath, "utf8"));

    const styles = readFileSync(stylesPath, "utf8");
    expect(styles).not.toMatch(/#[0-9a-fA-F]{3,8}\b/);
    expect(styles).not.toMatch(/font-weight\s*:\s*(?:600|700|800|900|bold)\b/i);

    const appTsx = readFileSync(path.join(terminalDir, "frontend", "App.tsx"), "utf8");
    expect(appTsx).not.toMatch(/#[0-9a-fA-F]{3,8}\b/);
    expect(hasForbiddenIconChar(appTsx)).toBe(false);
    expect(appTsx).not.toMatch(/\b(?:QuickJS|QJS|unish|RPC)\b/);

    const backendJs = readFileSync(backendPath, "utf8");
    expect(backendJs).toContain('import { createApp } from "indirect:app"');
    expect(backendJs).toContain("export default app;");

    const frontendFiles = collectFrontendFiles(terminalDir);
    expect(Object.keys(frontendFiles)).toContain("frontend/App.tsx");
    expect(Object.keys(frontendFiles)).toContain("frontend/lib/shell-addon.ts");
    expect(Object.keys(frontendFiles)).toContain("frontend/styles.css");

    const bundled = bundleAppFrontend({ entry: manifest.frontend.entry, files: frontendFiles });
    if (!bundled.ok) {
      throw new Error(`bundleAppFrontend failed:\n${bundled.errors.map((e) => e.message).join("\n")}`);
    }
    expect(bundled.ok).toBe(true);
    expect(bundled.modules.length).toBe(2);
    expect(bundled.modules[0]!.code).toContain('"@xterm/xterm"');
  });

  test("mounts real xterm.js Terminal app cleanly inside headless Obscura", async () => {
    await ensureObscuraBrowser();

    const manifest = JSON.parse(readFileSync(path.join(terminalDir, "manifest.json"), "utf8"));
    const frontendFiles = collectFrontendFiles(terminalDir);

    const res = await runAppFrontendLint({
      appId: "terminal",
      entry: manifest.frontend.entry,
      files: frontendFiles,
      meta: {
        id: manifest.id,
        name: manifest.name,
        description: manifest.description,
        capabilities: manifest.capabilities,
        backendStatus: "connected",
      },
      mockRpc: {
        getState: {
          homeDir: "/home/demo",
          tabs: [
            { id: "tab_1", title: "~", cwd: "/home/demo", createdAt: 1000, updatedAt: 1000 },
            { id: "tab_2", title: "projects", cwd: "/home/demo/projects", createdAt: 2000, updatedAt: 2000 },
          ],
          history: [
            { id: "h1", cmd: "ls -la", cwd: "/home/demo", exitCode: 0, durationMs: 14, createdAt: 2000 },
            { id: "h2", cmd: "git status -sb", cwd: "/home/demo/projects", exitCode: 0, durationMs: 32, createdAt: 1500 },
          ],
          snippets: [
            { id: "s1", title: "List files", cmd: "ls -la", description: "List files with details" },
            { id: "s2", title: "Git status", cmd: "git status -sb", description: "Inspect working tree" },
          ],
        },
        createTab: {
          tab: { id: "tab_3", title: "~", cwd: "/home/demo", createdAt: 3000, updatedAt: 3000 },
        },
        exec: {
          stdout: "README.md\nsrc/\n",
          stderr: "",
          exitCode: 0,
          durationMs: 11,
          cwd: "/home/demo",
          timedOut: false,
        },
        complete: {
          candidates: ["README.md", "src/"],
        },
        aiSuggest: {
          command: "find . -maxdepth 2 -type f",
          explanation: "Lists files up to two folders deep.",
        },
        saveSnippet: {
          snippet: { id: "s3", title: "Tree", cmd: "find . -maxdepth 2", description: "Folder tree" },
        },
        deleteSnippet: { ok: true, id: "s1" },
        clearHistory: { ok: true },
      },
      test: `
        export async function test() {
          const deadline = Date.now() + 2500;
          let xtermEl = null;
          let tabs = [];
          while (Date.now() < deadline) {
            xtermEl = document.querySelector(".term-viewport-wrap .xterm");
            tabs = Array.from(document.querySelectorAll('[role="tab"]'));
            if (xtermEl && tabs.length >= 2) break;
            await new Promise((r) => setTimeout(r, 30));
          }
          if (!xtermEl) throw new Error("Expected real xterm.js .xterm element to be mounted");
          if (tabs.length < 2) throw new Error("Expected at least 2 terminal tabs, got " + tabs.length);

          // Toggle Snippets drawer
          const buttons = Array.from(document.querySelectorAll("button"));
          const snippetsBtn = buttons.find((b) => b.textContent && b.textContent.trim() === "Snippets");
          if (!snippetsBtn) throw new Error("Snippets button missing");
          snippetsBtn.click();
          await new Promise((r) => setTimeout(r, 40));
          if (!document.querySelector(".term-drawer")) throw new Error("Snippets drawer did not open");

          // Toggle AI helper bar
          const aiBtn = buttons.find((b) => b.textContent && b.textContent.trim() === "AI helper");
          if (!aiBtn) throw new Error("AI helper button missing");
          aiBtn.click();
          await new Promise((r) => setTimeout(r, 40));
          if (!document.querySelector(".term-ai-bar")) throw new Error("AI helper bar did not open");
        }
      `,
    });

    if (!res.ok) {
      throw new Error(
        `Terminal Obscura lint failed:\n${res.errors.map((e) => `[${e.phase}] ${e.file || ""}:${e.line || ""} ${e.message}`).join("\n")}`,
      );
    }
    expect(res.ok).toBe(true);
    expect(res.errors).toEqual([]);
    expect(res.warnings ?? []).toEqual([]);
    expect(res.output).toContain("render: ok");
    expect(res.output).toContain("test: ok");
  }, 45_000);
});

/* ---------------- 4. Built-in Files App (tested automatically if present on disk) ---------------- */

const filesAppDir = path.join(BUILTIN_APPS_ROOT, "files");
const hasFilesFrontend = existsSync(path.join(filesAppDir, "frontend", "App.tsx"));

describe.if(hasFilesFrontend)("built-in Files Personal App", () => {
  test("manifest.json, icon.svg, styles.css, and frontend bundle pass all checks + real Obscura lint", async () => {
    await ensureObscuraBrowser();

    const manifest = JSON.parse(readFileSync(path.join(filesAppDir, "manifest.json"), "utf8"));
    expect(manifest.schemaVersion).toBe(1);
    expect(manifest.id).toBe("files");

    assertValidAppleIconSvg(readFileSync(path.join(filesAppDir, "icon.svg"), "utf8"));

    const stylesPath = path.join(filesAppDir, "frontend", "styles.css");
    if (existsSync(stylesPath)) {
      const styles = readFileSync(stylesPath, "utf8");
      expect(styles).not.toMatch(/#[0-9a-fA-F]{3,8}\b/);
    }

    const frontendFiles = collectFrontendFiles(filesAppDir);
    const bundled = bundleAppFrontend({ entry: manifest.frontend?.entry || "App.tsx", files: frontendFiles });
    if (!bundled.ok) {
      throw new Error(`Files bundleAppFrontend failed:\n${bundled.errors.map((e) => e.message).join("\n")}`);
    }
    expect(bundled.ok).toBe(true);

    const res = await runAppFrontendLint({
      appId: "files",
      entry: manifest.frontend?.entry || "App.tsx",
      files: frontendFiles,
      meta: {
        id: manifest.id,
        name: manifest.name,
        description: manifest.description,
        capabilities: manifest.capabilities,
        backendStatus: "connected",
      },
      mockRpc: {
        getOverview: {
          homeDir: "/home/demo",
          separator: "/",
          isWindows: false,
          quickAccess: [
            { label: "Home", path: "/home/demo", iconKind: "home" },
            { label: "Documents", path: "/home/demo/Documents", iconKind: "documents" },
          ],
          drives: [{ label: "Root (/)", shortLabel: "/", path: "/" }],
          favorites: [],
          recent: [],
        },
        listDir: {
          path: "/home/demo",
          name: "demo",
          parentPath: "/home",
          breadcrumbs: [
            { label: "/", path: "/" },
            { label: "home", path: "/home" },
            { label: "demo", path: "/home/demo" },
          ],
          entries: [
            {
              name: "Documents",
              path: "/home/demo/Documents",
              isDir: true,
              size: 0,
              modifiedAt: 1700000000000,
              kind: "Folder",
              ext: "",
            },
            {
              name: "notes.md",
              path: "/home/demo/notes.md",
              isDir: false,
              size: 1280,
              modifiedAt: 1700000000000,
              kind: "Markdown",
              ext: ".md",
            },
          ],
          stats: { total: 2, folders: 1, files: 1, totalBytes: 1280, hiddenCount: 0 },
          isPinned: false,
          truncated: false,
        },
      },
    });

    if (!res.ok) {
      throw new Error(
        `Files Obscura lint failed:\n${res.errors.map((e) => `[${e.phase}] ${e.file || ""}:${e.line || ""} ${e.message}`).join("\n")}`,
      );
    }
    expect(res.ok).toBe(true);
    expect(res.errors).toEqual([]);
    expect(res.output).toContain("render: ok");
  }, 45_000);
});
