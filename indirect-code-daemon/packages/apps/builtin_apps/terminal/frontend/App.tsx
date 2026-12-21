import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Terminal, FitAddon, SerializeAddon, Unicode11Addon } from "@xterm/xterm";
import { rpc, useAppToast, AppToaster } from "indirect/app";
import { cssVar } from "indirect/kit";
import { ShellAddon } from "./lib/shell-addon.ts";
import "./styles.css";

interface TabDoc {
  id: string;
  title: string;
  cwd: string;
  prevCwd?: string;
  customTitle?: boolean;
  createdAt?: number;
  updatedAt?: number;
}

interface HistoryDoc {
  id: string;
  cmd: string;
  cwd?: string;
  exitCode?: number;
  durationMs?: number;
  createdAt?: number;
}

interface SnippetDoc {
  id: string;
  title: string;
  cmd: string;
  description?: string;
  createdAt?: number;
}

interface StateResponse {
  homeDir?: string;
  tabs?: TabDoc[];
  history?: HistoryDoc[];
  snippets?: SnippetDoc[];
}

interface ExecResponse {
  stdout?: string;
  stderr?: string;
  exitCode?: number;
  durationMs?: number;
  cwd?: string;
  timedOut?: boolean;
  tab?: TabDoc | null;
  historyItem?: HistoryDoc | null;
}

interface TabRuntime {
  serialized: string;
  initialized: boolean;
  running: boolean;
  lastExitCode: number;
  pendingInput: string;
  abortController: AbortController | null;
}

type DrawerMode = "closed" | "snippets" | "history";

const RGB_COLOR_RE = /^rgba?\(\s*\d{1,3}\s*,\s*\d{1,3}\s*,\s*\d{1,3}(?:\s*,\s*(?:0|1|\d?\.\d+))?\s*\)$/;

function resolveThemeColor(varName: string, fallbackRgb: string): string {
  const resolved = cssVar(varName, fallbackRgb);
  if (typeof resolved === "string" && RGB_COLOR_RE.test(resolved.trim())) {
    return resolved.trim();
  }
  return fallbackRgb;
}

function withAlpha(rgb: string, alpha: number): string {
  const m = rgb.match(/^rgba?\(\s*(\d{1,3})\s*,\s*(\d{1,3})\s*,\s*(\d{1,3})/);
  if (!m) return `rgba(128, 128, 128, ${alpha})`;
  return `rgba(${m[1]}, ${m[2]}, ${m[3]}, ${alpha})`;
}

function buildXtermTheme() {
  const isLight =
    typeof document !== "undefined" &&
    document.documentElement.getAttribute("data-theme") === "light";

  const bg = resolveThemeColor("--gu-bg", isLight ? "rgb(255, 255, 255)" : "rgb(26, 26, 26)");
  const fg = resolveThemeColor("--gu-text", isLight ? "rgb(28, 28, 30)" : "rgb(235, 235, 238)");
  const dim = resolveThemeColor("--gu-text-faint", isLight ? "rgb(112, 112, 118)" : "rgb(142, 142, 148)");
  const brand = resolveThemeColor("--gu-brand", isLight ? "rgb(22, 146, 112)" : "rgb(66, 206, 152)");
  const ok = resolveThemeColor("--gu-ok", isLight ? "rgb(24, 140, 102)" : "rgb(74, 212, 154)");
  const warn = resolveThemeColor("--gu-warn", isLight ? "rgb(180, 120, 28)" : "rgb(226, 178, 84)");
  const danger = resolveThemeColor("--gu-danger", isLight ? "rgb(198, 48, 62)" : "rgb(236, 104, 116)");
  const blue = resolveThemeColor("--gu-chart-4", isLight ? "rgb(42, 110, 198)" : "rgb(104, 176, 236)");
  const magenta = resolveThemeColor("--gu-chart-2", isLight ? "rgb(128, 76, 196)" : "rgb(182, 134, 238)");
  const surface = resolveThemeColor("--gu-elev", isLight ? "rgb(246, 246, 248)" : "rgb(36, 36, 40)");

  return {
    background: bg,
    foreground: fg,
    cursor: brand,
    cursorAccent: bg,
    selectionBackground: withAlpha(brand, isLight ? 0.24 : 0.32),
    selectionInactiveBackground: withAlpha(dim, 0.2),
    black: isLight ? fg : surface,
    red: danger,
    green: ok,
    yellow: warn,
    blue,
    magenta,
    cyan: brand,
    white: isLight ? dim : fg,
    brightBlack: dim,
    brightRed: danger,
    brightGreen: ok,
    brightYellow: warn,
    brightBlue: blue,
    brightMagenta: magenta,
    brightCyan: brand,
    brightWhite: fg,
  };
}

function formatShortPath(cwd: string, homeDir: string): string {
  const raw = String(cwd || "").trim();
  if (!raw) return "~";
  const slashRaw = raw.replace(/\\/g, "/");
  const normRaw = slashRaw.replace(/\/+$/, "");
  const displayRaw =
    normRaw === "" && slashRaw.startsWith("/")
      ? "/"
      : /^[A-Za-z]:$/.test(normRaw)
        ? normRaw + "/"
        : normRaw || raw;
  if (!homeDir) return displayRaw;
  const normHome = homeDir.replace(/\\/g, "/").replace(/\/+$/, "");
  if (!normHome) return displayRaw;
  const isWin = /^[A-Za-z]:/.test(normHome);
  const cmpRaw = isWin ? normRaw.toLowerCase() : normRaw;
  const cmpHome = isWin ? normHome.toLowerCase() : normHome;
  if (cmpRaw === cmpHome) return "~";
  if (cmpRaw.startsWith(cmpHome + "/")) {
    return "~" + normRaw.slice(normHome.length);
  }
  return displayRaw;
}

function buildPrompt(cwd: string, homeDir: string, lastExitCode: number): string {
  const display = formatShortPath(cwd, homeDir);
  const statusPrefix = lastExitCode !== 0 ? `\x1b[31m[${lastExitCode}]\x1b[0m ` : "";
  return `${statusPrefix}\x1b[32m${display}\x1b[0m \x1b[90m$\x1b[0m `;
}

function formatDuration(ms?: number): string {
  if (typeof ms !== "number" || !Number.isFinite(ms) || ms < 0) return "";
  if (ms < 1000) return `${Math.round(ms)}ms`;
  return `${(ms / 1000).toFixed(1)}s`;
}

function hasAnsiEscape(text: string): boolean {
  return text.includes("\x1b[");
}

export default function App() {
  const { info, error: toastError, success: toastSuccess } = useAppToast();

  const [homeDir, setHomeDir] = useState<string>("");
  const [tabs, setTabs] = useState<TabDoc[]>([]);
  const [activeTabId, setActiveTabId] = useState<string>("");
  const [history, setHistory] = useState<HistoryDoc[]>([]);
  const [snippets, setSnippets] = useState<SnippetDoc[]>([]);
  const [drawer, setDrawer] = useState<DrawerMode>("closed");
  const [historySearch, setHistorySearch] = useState<string>("");
  const [runningMap, setRunningMap] = useState<Record<string, boolean>>({});
  const [lastExitMap, setLastExitMap] = useState<Record<string, number>>({});

  // Tab inline rename state
  const [renamingTabId, setRenamingTabId] = useState<string>("");
  const [renameDraft, setRenameDraft] = useState<string>("");

  // AI helper state
  const [aiOpen, setAiOpen] = useState<boolean>(false);
  const [aiPrompt, setAiPrompt] = useState<string>("");
  const [aiLoading, setAiLoading] = useState<boolean>(false);
  const [aiError, setAiError] = useState<string>("");
  const [aiSuggestion, setAiSuggestion] = useState<{ command: string; explanation: string } | null>(null);

  // Add snippet state
  const [addingSnippet, setAddingSnippet] = useState<boolean>(false);
  const [snippetTitle, setSnippetTitle] = useState<string>("");
  const [snippetCmd, setSnippetCmd] = useState<string>("");
  const [snippetDesc, setSnippetDesc] = useState<string>("");
  const [savingSnippet, setSavingSnippet] = useState<boolean>(false);

  const viewportRef = useRef<HTMLDivElement | null>(null);
  const aiInputRef = useRef<HTMLInputElement | null>(null);
  const termRef = useRef<Terminal | null>(null);
  const fitRef = useRef<FitAddon | null>(null);
  const serializeRef = useRef<SerializeAddon | null>(null);
  const shellRef = useRef<ShellAddon | null>(null);

  const tabsRef = useRef<TabDoc[]>([]);
  const activeTabIdRef = useRef<string>("");
  const homeDirRef = useRef<string>("");
  homeDirRef.current = homeDir;
  const mountedRef = useRef<boolean>(true);
  const runtimesRef = useRef<Map<string, TabRuntime>>(new Map());
  const loopGenRef = useRef<number>(0);
  const renamingCommitRef = useRef<boolean>(false);

  const updateTabs = useCallback((updater: TabDoc[] | ((prev: TabDoc[]) => TabDoc[])) => {
    const next = typeof updater === "function" ? updater(tabsRef.current) : updater;
    tabsRef.current = next;
    setTabs(next);
  }, []);

  const getTabRuntime = useCallback((tabId: string): TabRuntime => {
    let rt = runtimesRef.current.get(tabId);
    if (!rt) {
      rt = {
        serialized: "",
        initialized: false,
        running: false,
        lastExitCode: 0,
        pendingInput: "",
        abortController: null,
      };
      runtimesRef.current.set(tabId, rt);
    }
    return rt;
  }, []);

  const fitTerminal = useCallback(() => {
    const el = viewportRef.current;
    const fit = fitRef.current;
    if (!el || !fit) return;
    if (el.clientWidth < 32 || el.clientHeight < 32) return;
    try {
      fit.fit();
    } catch {
      // Ignore transient fit calls during teardown or hidden layout.
    }
  }, []);

  const captureCurrentTabBuffer = useCallback(async (tabId: string) => {
    if (!tabId) return;
    const rt = getTabRuntime(tabId);
    const shell = shellRef.current;
    const ser = serializeRef.current;
    if (shell && shell.isReading()) {
      rt.pendingInput = shell.getInput();
      await shell.abortAndClear();
    }
    if (ser) {
      try {
        rt.serialized = ser.serialize();
      } catch {
        // Ignore serialization failure if terminal not yet opened.
      }
    }
  }, [getTabRuntime]);

  const executeCommandInTab = useCallback(async (tabId: string, rawCommand: string) => {
    const cmd = rawCommand.trim();
    const shell = shellRef.current;
    const term = termRef.current;
    if (!shell || !term || !cmd) return;

    const rt = getTabRuntime(tabId);
    const currentTab = tabsRef.current.find((t) => t.id === tabId);
    const cwd = currentTab?.cwd || homeDirRef.current || ".";

    if (cmd === "clear" || cmd === "cls") {
      rt.lastExitCode = 0;
      setLastExitMap((prev) => ({ ...prev, [tabId]: 0 }));
      if (activeTabIdRef.current === tabId) {
        term.reset();
      }
      rt.serialized = "";
      return;
    }

    if (cmd === "help") {
      rt.lastExitCode = 0;
      setLastExitMap((prev) => ({ ...prev, [tabId]: 0 }));
      const helpLines = [
        "",
        "\x1b[32mShortcuts\x1b[0m",
        "  Tab                Autocomplete commands, git subcommands, and paths",
        "  Up / Down          Browse command history",
        "  Ctrl+A / Ctrl+E    Jump to start / end of line",
        "  Alt+B / Alt+F      Jump backward / forward one word (or Ctrl+Left / Ctrl+Right)",
        "  Ctrl+W             Delete previous word (or Ctrl+Backspace)",
        "  Ctrl+U / Ctrl+K    Clear to start / end of line",
        "  Ctrl+L             Clear screen",
        "  Ctrl+C             Copy selection, or cancel current command",
        "  Ctrl+/             Toggle AI command helper",
        "",
        "\x1b[32mBuilt-in helpers\x1b[0m",
        "  clear              Clear the current tab screen",
        "  help               Show this quick reference",
        "",
      ].join("\r\n");
      if (activeTabIdRef.current === tabId) {
        await shell.println(helpLines);
      } else {
        rt.serialized += helpLines + "\r\n";
      }
      return;
    }

    const controller = new AbortController();
    rt.running = true;
    rt.abortController = controller;
    setRunningMap((prev) => ({ ...prev, [tabId]: true }));

    try {
      const res = (await rpc(
        "exec",
        {
          tabId,
          cmd: rawCommand,
          cwd,
          cols: term.cols || 80,
          rows: term.rows || 24,
        },
        { timeoutMs: 120000, signal: controller.signal },
      )) as ExecResponse | null;

      if (!mountedRef.current) return;

      const stdout = typeof res?.stdout === "string" ? res.stdout : "";
      const stderr = typeof res?.stderr === "string" ? res.stderr : "";
      const exitCode = typeof res?.exitCode === "number" ? res.exitCode : 0;
      const timedOut = Boolean(res?.timedOut);

      rt.lastExitCode = exitCode;
      setLastExitMap((prev) => ({ ...prev, [tabId]: exitCode }));

      let renderedOut = "";
      if (stdout) {
        renderedOut += stdout.endsWith("\n") ? stdout : stdout + "\n";
      }
      if (stderr) {
        const formattedErr = hasAnsiEscape(stderr) ? stderr : `\x1b[31m${stderr}\x1b[0m`;
        renderedOut += formattedErr.endsWith("\n") ? formattedErr : formattedErr + "\n";
      }
      if (timedOut) {
        renderedOut += "\x1b[33mCommand timed out.\x1b[0m\n";
      }

      if (renderedOut) {
        if (activeTabIdRef.current === tabId) {
          await shell.print(renderedOut);
        } else {
          rt.serialized += renderedOut.replace(/\r\n/g, "\n").replace(/\n/g, "\r\n");
        }
      }

      if (res?.tab) {
        const updatedTab = res.tab;
        updateTabs((prev) => prev.map((t) => (t.id === updatedTab.id ? updatedTab : t)));
      } else if (res?.cwd) {
        const nextCwd = res.cwd;
        updateTabs((prev) => prev.map((t) => (t.id === tabId ? { ...t, cwd: nextCwd } : t)));
      }

      if (res?.historyItem) {
        const item = res.historyItem;
        setHistory((prev) => [item, ...prev.filter((h) => h.id !== item.id)].slice(0, 250));
      }
    } catch (err) {
      if (!mountedRef.current) return;
      const aborted = Boolean((err as { aborted?: boolean; name?: string })?.aborted || (err as Error)?.name === "AbortError");
      const msg = aborted
        ? "\x1b[33mCancelled.\x1b[0m\n"
        : `\x1b[31m${err instanceof Error ? err.message : String(err)}\x1b[0m\n`;
      rt.lastExitCode = aborted ? 130 : 1;
      setLastExitMap((prev) => ({ ...prev, [tabId]: rt.lastExitCode }));
      if (activeTabIdRef.current === tabId) {
        await shell.print(msg);
      } else {
        rt.serialized += msg.replace(/\n/g, "\r\n");
      }
    } finally {
      rt.running = false;
      rt.abortController = null;
      if (mountedRef.current) {
        setRunningMap((prev) => ({ ...prev, [tabId]: false }));
      }
    }
  }, [getTabRuntime, updateTabs]);

  const startTabPromptLoop = useCallback(async (tabId: string) => {
    const gen = ++loopGenRef.current;
    const shell = shellRef.current;
    const term = termRef.current;
    if (!shell || !term || !tabId) return;

    const rt = getTabRuntime(tabId);
    term.reset();

    if (rt.serialized) {
      rt.initialized = true;
      const restored = rt.serialized.replace(/(?:\r?\n[ \t]*)+$/g, "").replace(/\r+$/g, "");
      if (restored) {
        await shell.writeAsync(restored.endsWith("\n") ? restored : restored + "\r\n");
      }
    } else if (!rt.initialized) {
      rt.initialized = true;
      await shell.println("\x1b[90mType a command, press Tab to autocomplete, or type help.\x1b[0m");
    }

    if (gen !== loopGenRef.current || !mountedRef.current) return;

    if (rt.pendingInput) {
      const draft = rt.pendingInput;
      rt.pendingInput = "";
      void shell.setInput(draft);
    }

    while (gen === loopGenRef.current && mountedRef.current && activeTabIdRef.current === tabId) {
      if (rt.running) {
        await new Promise<void>((r) => setTimeout(r, 80));
        continue;
      }
      const tab = tabsRef.current.find((t) => t.id === tabId);
      const cwd = tab?.cwd || homeDirRef.current || ".";
      const ps1 = buildPrompt(cwd, homeDirRef.current, rt.lastExitCode);

      let input: string;
      try {
        input = await shell.read(ps1, "\x1b[90m>\x1b[0m ");
      } catch (err) {
        if (err instanceof Error && err.message === "EOF") {
          if (gen !== loopGenRef.current || !mountedRef.current || activeTabIdRef.current !== tabId) {
            break;
          }
          await shell.writeAsync("\r\n");
          continue;
        }
        break;
      }
      if (gen !== loopGenRef.current || !mountedRef.current || activeTabIdRef.current !== tabId) {
        break;
      }
      const trimmed = input.trim();
      if (!trimmed) continue;
      await executeCommandInTab(tabId, input);
    }
  }, [executeCommandInTab, getTabRuntime]);

  const stopRunningInActiveTab = useCallback(() => {
    const tabId = activeTabIdRef.current;
    if (!tabId) return;
    const rt = runtimesRef.current.get(tabId);
    if (rt?.running && rt.abortController) {
      rt.abortController.abort();
    }
  }, []);

  const switchToTab = useCallback(async (nextTabId: string, focusTerminal = true) => {
    if (!nextTabId || nextTabId === activeTabIdRef.current) return;
    const prevTabId = activeTabIdRef.current;
    const switchGen = ++loopGenRef.current;
    if (prevTabId) {
      await captureCurrentTabBuffer(prevTabId);
    }
    if (!mountedRef.current || loopGenRef.current !== switchGen) return;
    activeTabIdRef.current = nextTabId;
    setActiveTabId(nextTabId);
    void startTabPromptLoop(nextTabId);
    if (focusTerminal) {
      termRef.current?.focus();
    }
  }, [captureCurrentTabBuffer, startTabPromptLoop]);

  const handleCreateTab = useCallback(async () => {
    const active = tabsRef.current.find((t) => t.id === activeTabIdRef.current);
    try {
      const res = (await rpc("createTab", { cwd: active?.cwd || homeDirRef.current })) as { tab?: TabDoc };
      if (!mountedRef.current || !res?.tab) return;
      const newTab = res.tab;
      const prevId = activeTabIdRef.current;
      const switchGen = ++loopGenRef.current;
      if (prevId) {
        await captureCurrentTabBuffer(prevId);
      }
      if (!mountedRef.current) return;
      updateTabs((prev) => [...prev, newTab]);
      if (loopGenRef.current !== switchGen) return;
      activeTabIdRef.current = newTab.id;
      setActiveTabId(newTab.id);
      void startTabPromptLoop(newTab.id);
      termRef.current?.focus();
    } catch (e) {
      toastError(e instanceof Error ? e.message : "Could not open a new tab");
    }
  }, [captureCurrentTabBuffer, startTabPromptLoop, toastError, updateTabs]);

  const handleCloseTab = useCallback(async (tabId: string, ev: React.MouseEvent) => {
    ev.stopPropagation();
    if (!tabsRef.current.some((t) => t.id === tabId)) return;

    const rt = runtimesRef.current.get(tabId);
    if (rt?.abortController) {
      rt.abortController.abort();
    }
    runtimesRef.current.delete(tabId);

    const wasActive = activeTabIdRef.current === tabId;
    const remaining = tabsRef.current.filter((t) => t.id !== tabId);

    if (wasActive) {
      loopGenRef.current++;
      shellRef.current?.abort(false);
    }

    updateTabs(remaining);

    if (remaining.length > 0) {
      if (wasActive) {
        const next = remaining[remaining.length - 1]!;
        activeTabIdRef.current = next.id;
        setActiveTabId(next.id);
        void startTabPromptLoop(next.id);
        termRef.current?.focus();
      }
      try {
        await rpc("closeTab", { tabId });
      } catch {
        // Keep UI responsive even if backend already removed the tab.
      }
      return;
    }

    activeTabIdRef.current = "";
    setActiveTabId("");
    try {
      await rpc("closeTab", { tabId });
    } catch {
      // Keep UI responsive even if backend already removed the tab.
    }

    if (!mountedRef.current || tabsRef.current.length > 0) return;

    try {
      const res = (await rpc("createTab", { cwd: homeDirRef.current })) as { tab?: TabDoc };
      if (mountedRef.current && res?.tab && tabsRef.current.length === 0) {
        shellRef.current?.abort(false);
        updateTabs([res.tab]);
        activeTabIdRef.current = res.tab.id;
        setActiveTabId(res.tab.id);
        void startTabPromptLoop(res.tab.id);
        termRef.current?.focus();
      }
    } catch {
      if (mountedRef.current && tabsRef.current.length === 0) {
        updateTabs([]);
        activeTabIdRef.current = "";
        setActiveTabId("");
      }
    }
  }, [startTabPromptLoop, updateTabs]);

  const commitTabRename = useCallback(async () => {
    if (renamingCommitRef.current) return;
    renamingCommitRef.current = true;
    const tabId = renamingTabId;
    const title = renameDraft.trim();
    setRenamingTabId("");
    setRenameDraft("");
    termRef.current?.focus();
    if (!tabId || !title) return;
    try {
      const res = (await rpc("renameTab", { tabId, title })) as { tab?: TabDoc };
      if (mountedRef.current && res?.tab) {
        const updated = res.tab;
        updateTabs((prev) => prev.map((t) => (t.id === updated.id ? updated : t)));
      }
    } catch (e) {
      toastError(e instanceof Error ? e.message : "Could not rename tab");
    }
  }, [renameDraft, renamingTabId, toastError, updateTabs]);

  const handleInsertCommand = useCallback((cmd: string) => {
    const shell = shellRef.current;
    if (!shell) return;
    if (typeof window !== "undefined" && window.innerWidth <= 768) {
      setDrawer("closed");
    }
    void shell.setInput(cmd);
    termRef.current?.focus();
  }, []);

  const handleRunCommandNow = useCallback(async (cmd: string) => {
    const trimmed = cmd.trim();
    const tabId = activeTabIdRef.current;
    const shell = shellRef.current;
    if (!trimmed || !tabId || !shell) return;
    const rt = getTabRuntime(tabId);
    if (rt.running) {
      info("Wait for the current command to finish, or click Stop");
      return;
    }
    if (typeof window !== "undefined" && window.innerWidth <= 768) {
      setDrawer("closed");
    }
    await shell.setInput(trimmed);
    termRef.current?.paste("\r");
    termRef.current?.focus();
  }, [getTabRuntime, info]);

  const handleClearScreen = useCallback(async () => {
    const tabId = activeTabIdRef.current;
    const term = termRef.current;
    const shell = shellRef.current;
    if (!term || !tabId) return;
    const rt = getTabRuntime(tabId);
    rt.lastExitCode = 0;
    setLastExitMap((prev) => ({ ...prev, [tabId]: 0 }));
    if (shell && shell.isReading()) {
      const clearGen = ++loopGenRef.current;
      rt.pendingInput = shell.getInput();
      await shell.abortAndClear();
      if (!mountedRef.current || loopGenRef.current !== clearGen || activeTabIdRef.current !== tabId) {
        return;
      }
      rt.serialized = "";
      term.reset();
      void startTabPromptLoop(tabId);
    } else {
      rt.serialized = "";
      term.reset();
    }
    term.focus();
  }, [getTabRuntime, startTabPromptLoop]);

  const handleAiSubmit = useCallback(async (ev: React.FormEvent) => {
    ev.preventDefault();
    const prompt = aiPrompt.trim();
    if (!prompt || aiLoading) return;
    const active = tabsRef.current.find((t) => t.id === activeTabIdRef.current);
    setAiLoading(true);
    setAiError("");
    try {
      const res = (await rpc(
        "aiSuggest",
        { prompt, cwd: active?.cwd || homeDirRef.current },
        { timeoutMs: 30000 },
      )) as { command?: string; explanation?: string };
      if (!mountedRef.current) return;
      if (res?.command) {
        setAiSuggestion({
          command: res.command,
          explanation: res.explanation || "Suggested command for your request.",
        });
      } else {
        setAiError("No command was returned for that request.");
      }
    } catch (e) {
      if (mountedRef.current) {
        setAiError(e instanceof Error ? e.message : "Could not generate a suggestion right now.");
      }
    } finally {
      if (mountedRef.current) setAiLoading(false);
    }
  }, [aiLoading, aiPrompt]);

  const handleSaveSnippet = useCallback(async (ev: React.FormEvent) => {
    ev.preventDefault();
    const title = snippetTitle.trim();
    const cmd = snippetCmd.trim();
    const description = snippetDesc.trim();
    if (!title || !cmd || savingSnippet) return;
    setSavingSnippet(true);
    try {
      const res = (await rpc("saveSnippet", { title, cmd, description })) as { snippet?: SnippetDoc };
      if (mountedRef.current && res?.snippet) {
        const added = res.snippet;
        setSnippets((prev) => [...prev, added]);
        setSnippetTitle("");
        setSnippetCmd("");
        setSnippetDesc("");
        setAddingSnippet(false);
        toastSuccess("Snippet saved");
      }
    } catch (e) {
      toastError(e instanceof Error ? e.message : "Could not save snippet");
    } finally {
      if (mountedRef.current) setSavingSnippet(false);
    }
  }, [savingSnippet, snippetCmd, snippetDesc, snippetTitle, toastError, toastSuccess]);

  const handleDeleteSnippet = useCallback(async (id: string) => {
    try {
      await rpc("deleteSnippet", { id });
      if (mountedRef.current) {
        setSnippets((prev) => prev.filter((s) => s.id !== id));
      }
    } catch (e) {
      toastError(e instanceof Error ? e.message : "Could not delete snippet");
    }
  }, [toastError]);

  const handleClearHistory = useCallback(async () => {
    try {
      await rpc("clearHistory", {});
      if (mountedRef.current) {
        setHistory([]);
        shellRef.current?.history.seed([]);
        info("History cleared");
      }
    } catch (e) {
      toastError(e instanceof Error ? e.message : "Could not clear history");
    }
  }, [info, toastError]);

  // Global keyboard shortcut: Ctrl+/ toggles the inline AI helper bar.
  useEffect(() => {
    const onKeyDown = (ev: KeyboardEvent) => {
      if ((ev.ctrlKey || ev.metaKey) && ev.key === "/") {
        ev.preventDefault();
        setAiOpen((prev) => {
          const next = !prev;
          if (next) {
            setTimeout(() => aiInputRef.current?.focus(), 20);
          } else {
            termRef.current?.focus();
          }
          return next;
        });
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, []);

  // Re-fit terminal whenever drawer or AI bar layout changes.
  useEffect(() => {
    const raf = requestAnimationFrame(() => fitTerminal());
    return () => cancelAnimationFrame(raf);
  }, [drawer, aiOpen, aiSuggestion, fitTerminal]);

  // Mount xterm.js + addons + theme sync + initial backend state load.
  useEffect(() => {
    mountedRef.current = true;
    const container = viewportRef.current;
    if (!container) return;

    const term = new Terminal({
      cursorBlink: true,
      cursorStyle: "bar",
      allowProposedApi: true,
      fontFamily: '"JetBrains Mono", ui-monospace, "SF Mono", Menlo, Consolas, monospace',
      fontSize: 13.5,
      lineHeight: 1.42,
      scrollback: 3000,
      theme: buildXtermTheme(),
    });

    const fitAddon = new FitAddon();
    const serializeAddon = new SerializeAddon();
    const unicodeAddon = new Unicode11Addon();
    const shellAddon = new ShellAddon({
      historySize: 250,
      maxAutocompleteEntries: 80,
      enableAutocomplete: true,
      copyOnSelectRightClickPaste: true,
      onCopy: () => info("Copied selection"),
      onInterrupt: () => stopRunningInActiveTab(),
    });

    shellAddon.addAutocompleteHandler(async (inputFragment: string) => {
      const active = tabsRef.current.find((t) => t.id === activeTabIdRef.current);
      const cwd = active?.cwd || homeDirRef.current || ".";
      try {
        const res = (await rpc(
          "complete",
          { cwd, line: inputFragment },
          { timeoutMs: 4000 },
        )) as { candidates?: string[] } | null;
        return Array.isArray(res?.candidates) ? res.candidates : [];
      } catch {
        return [];
      }
    });

    term.loadAddon(fitAddon);
    term.loadAddon(serializeAddon);
    term.loadAddon(unicodeAddon);
    term.loadAddon(shellAddon as unknown as { activate(t: Terminal): void; dispose(): void });
    try {
      term.unicode.activeVersion = "11";
    } catch {
      // Fallback gracefully if unicode version activation is unavailable.
    }

    term.open(container);
    termRef.current = term;
    fitRef.current = fitAddon;
    serializeRef.current = serializeAddon;
    shellRef.current = shellAddon;

    let fitRafId = 0;
    const scheduleFit = () => {
      if (fitRafId) cancelAnimationFrame(fitRafId);
      fitRafId = requestAnimationFrame(() => {
        fitRafId = 0;
        fitTerminal();
      });
    };
    scheduleFit();

    const resizeObserver =
      typeof ResizeObserver === "function"
        ? new ResizeObserver(() => scheduleFit())
        : null;
    resizeObserver?.observe(container);

    const themeObserver =
      typeof MutationObserver === "function"
        ? new MutationObserver(() => {
            if (termRef.current) {
              termRef.current.options.theme = buildXtermTheme();
            }
          })
        : null;
    themeObserver?.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ["data-theme", "data-accent"],
    });

    const loadInitial = async () => {
      try {
        const res = (await rpc("getState", {}, { timeoutMs: 12000 })) as StateResponse | null;
        if (!mountedRef.current) return;
        const resolvedHome = typeof res?.homeDir === "string" ? res.homeDir : "";
        const loadedTabs = Array.isArray(res?.tabs) && res.tabs.length > 0
          ? res.tabs
          : [{ id: "tab_default", title: "~", cwd: resolvedHome || "." }];
        const loadedHistory = Array.isArray(res?.history) ? res.history : [];
        const loadedSnippets = Array.isArray(res?.snippets) ? res.snippets : [];

        setHomeDir(resolvedHome);
        homeDirRef.current = resolvedHome;
        updateTabs(loadedTabs);
        setHistory(loadedHistory);
        setSnippets(loadedSnippets);

        // Seed ShellAddon readline history in chronological order (oldest -> newest).
        const chronological = [...loadedHistory]
          .reverse()
          .map((h) => h.cmd)
          .filter((c): c is string => typeof c === "string" && c.trim().length > 0);
        shellAddon.history.seed(chronological);

        const firstTab = loadedTabs[0]!;
        activeTabIdRef.current = firstTab.id;
        setActiveTabId(firstTab.id);
        void startTabPromptLoop(firstTab.id);
      } catch {
        if (!mountedRef.current) return;
        const fallbackTab: TabDoc = { id: "tab_local", title: "~", cwd: "." };
        updateTabs([fallbackTab]);
        activeTabIdRef.current = fallbackTab.id;
        setActiveTabId(fallbackTab.id);
        void startTabPromptLoop(fallbackTab.id);
      }
    };
    void loadInitial();

    return () => {
      mountedRef.current = false;
      loopGenRef.current++;
      if (fitRafId) cancelAnimationFrame(fitRafId);
      resizeObserver?.disconnect();
      themeObserver?.disconnect();
      for (const rt of runtimesRef.current.values()) {
        if (rt.abortController) rt.abortController.abort();
      }
      runtimesRef.current.clear();
      shellAddon.dispose();
      try { fitAddon.dispose(); } catch {}
      try { serializeAddon.dispose(); } catch {}
      try { unicodeAddon.dispose(); } catch {}
      try { term.dispose(); } catch {}
      termRef.current = null;
      fitRef.current = null;
      serializeRef.current = null;
      shellRef.current = null;
    };
  }, [fitTerminal, info, startTabPromptLoop, stopRunningInActiveTab, updateTabs]);

  const activeTab = useMemo(
    () => tabs.find((t) => t.id === activeTabId) || tabs[0] || null,
    [tabs, activeTabId],
  );
  const activeBusy = Boolean(activeTab && runningMap[activeTab.id]);
  const activeExitCode = activeTab ? (lastExitMap[activeTab.id] ?? 0) : 0;

  const filteredHistory = useMemo(() => {
    const q = historySearch.trim().toLowerCase();
    if (!q) return history;
    return history.filter(
      (item) =>
        item.cmd.toLowerCase().includes(q) ||
        (item.cwd && item.cwd.toLowerCase().includes(q)),
    );
  }, [history, historySearch]);

  const toggleDrawer = (mode: "snippets" | "history") => {
    setDrawer((prev) => (prev === mode ? "closed" : mode));
  };

  return (
    <div className="term-app">
      <header className="term-chrome">
        <div className="term-tabs-strip" role="tablist" aria-label="Terminal tabs">
          {tabs.map((tab, idx) => {
            const isActive = tab.id === activeTabId;
            const isBusy = Boolean(runningMap[tab.id]);
            const isRenaming = renamingTabId === tab.id;
            return (
              <div
                key={tab.id}
                role="tab"
                tabIndex={isActive ? 0 : -1}
                aria-selected={isActive}
                className={`term-tab${isActive ? " is-active" : ""}`}
                onClick={() => void switchToTab(tab.id)}
                onDoubleClick={() => {
                  renamingCommitRef.current = false;
                  setRenamingTabId(tab.id);
                  setRenameDraft(tab.title || "~");
                }}
                onKeyDown={(ev) => {
                  if (isRenaming) return;
                  const target = ev.target as HTMLElement | null;
                  if (target && target.tagName === "INPUT") return;
                  if (ev.key === "Enter" || ev.key === " ") {
                    if (target && target.tagName === "BUTTON") return;
                    ev.preventDefault();
                    void switchToTab(tab.id, true);
                  } else if (ev.key === "ArrowRight" || ev.key === "ArrowLeft") {
                    if (tabs.length <= 1) return;
                    ev.preventDefault();
                    const delta = ev.key === "ArrowRight" ? 1 : -1;
                    const nextIdx = (idx + delta + tabs.length) % tabs.length;
                    const nextTab = tabs[nextIdx];
                    if (nextTab) {
                      void switchToTab(nextTab.id, false);
                      const strip = ev.currentTarget.parentElement;
                      const nextEl = strip?.querySelectorAll<HTMLElement>('[role="tab"]')[nextIdx];
                      nextEl?.focus();
                    }
                  }
                }}
                title={tab.cwd || tab.title}
              >
                <span className={`term-tab-dot${isBusy ? " is-busy" : ""}`} />
                {isRenaming ? (
                  <input
                    className="term-tab-rename-input"
                    value={renameDraft}
                    autoFocus
                    onClick={(ev) => ev.stopPropagation()}
                    onChange={(ev) => setRenameDraft(ev.target.value)}
                    onBlur={() => void commitTabRename()}
                    onKeyDown={(ev) => {
                      if (ev.key === "Enter") {
                        ev.preventDefault();
                        void commitTabRename();
                      } else if (ev.key === "Escape") {
                        renamingCommitRef.current = true;
                        setRenamingTabId("");
                        setRenameDraft("");
                        termRef.current?.focus();
                      }
                    }}
                  />
                ) : (
                  <span className="term-tab-title">{tab.title || "~"}</span>
                )}
                <button
                  type="button"
                  className="term-tab-close"
                  aria-label={`Close ${tab.title || "tab"}`}
                  onClick={(ev) => void handleCloseTab(tab.id, ev)}
                >
                  ×
                </button>
              </div>
            );
          })}
          <button
            type="button"
            className="term-new-tab-btn"
            aria-label="New tab"
            title="New tab"
            onClick={() => void handleCreateTab()}
          >
            +
          </button>
        </div>

        <div className="term-actions">
          {activeBusy && (
            <button
              type="button"
              className="term-action-btn is-danger"
              onClick={stopRunningInActiveTab}
              title="Stop running command (Ctrl+C)"
            >
              Stop
            </button>
          )}
          <button
            type="button"
            className={`term-action-btn${aiOpen ? " is-active" : ""}`}
            onClick={() => {
              setAiOpen((prev) => {
                const next = !prev;
                if (next) setTimeout(() => aiInputRef.current?.focus(), 20);
                return next;
              });
            }}
            title="AI command helper (Ctrl+/)"
          >
            AI helper
          </button>
          <button
            type="button"
            className={`term-action-btn${drawer === "snippets" ? " is-active" : ""}`}
            onClick={() => toggleDrawer("snippets")}
          >
            Snippets
          </button>
          <button
            type="button"
            className={`term-action-btn${drawer === "history" ? " is-active" : ""}`}
            onClick={() => toggleDrawer("history")}
          >
            History
          </button>
          <button
            type="button"
            className="term-action-btn"
            onClick={() => void handleClearScreen()}
            title="Clear screen (Ctrl+L)"
          >
            Clear
          </button>
        </div>
      </header>

      {aiOpen && (
        <section className="term-ai-bar" aria-label="AI command helper">
          <form className="term-ai-row" onSubmit={(ev) => void handleAiSubmit(ev)}>
            <span className="term-ai-label">AI helper</span>
            <input
              ref={aiInputRef}
              className="term-ai-input"
              value={aiPrompt}
              onChange={(ev) => setAiPrompt(ev.target.value)}
              onKeyDown={(ev) => {
                if (ev.key === "Escape") {
                  setAiOpen(false);
                  termRef.current?.focus();
                }
              }}
              placeholder="Describe what you want to do (e.g. find log files larger than 10MB)"
            />
            <button
              type="submit"
              className="gu-btn-primary gu-btn-sm"
              disabled={aiLoading || !aiPrompt.trim()}
            >
              {aiLoading ? "Thinking..." : "Suggest"}
            </button>
            <button
              type="button"
              className="gu-btn-ghost gu-btn-sm"
              onClick={() => {
                setAiOpen(false);
                termRef.current?.focus();
              }}
            >
              Close
            </button>
          </form>

          {aiError && <div className="term-ai-error">{aiError}</div>}

          {aiSuggestion && (
            <div className="term-ai-result">
              <div className="term-ai-result-info">
                <code className="term-ai-cmd">{aiSuggestion.command}</code>
                <span className="term-ai-desc">{aiSuggestion.explanation}</span>
              </div>
              <div className="term-ai-result-actions">
                <button
                  type="button"
                  className="gu-btn gu-btn-sm"
                  onClick={() => handleInsertCommand(aiSuggestion.command)}
                >
                  Insert
                </button>
                <button
                  type="button"
                  className="gu-btn-primary gu-btn-sm"
                  onClick={() => void handleRunCommandNow(aiSuggestion.command)}
                >
                  Run
                </button>
              </div>
            </div>
          )}
        </section>
      )}

      <div className="term-workspace">
        <main className="term-stage">
          <div
            ref={viewportRef}
            className="term-viewport-wrap"
            onClick={() => termRef.current?.focus()}
          />
          <footer className="term-status">
            <span className="term-status-path" title={activeTab?.cwd || homeDir || "~"}>
              {formatShortPath(activeTab?.cwd || homeDir || "~", homeDir)}
            </span>
            <div className="term-status-hints">
              {activeBusy ? (
                <span>Running...</span>
              ) : (
                <span className={`term-status-exit ${activeExitCode === 0 ? "is-ok" : "is-err"}`}>
                  exit {activeExitCode}
                </span>
              )}
              <span>Tab complete</span>
              <span>Ctrl+/ AI</span>
            </div>
          </footer>
        </main>

        {drawer !== "closed" && (
          <>
            <div
              className="term-drawer-backdrop"
              onClick={() => {
                setDrawer("closed");
                termRef.current?.focus();
              }}
            />
            <aside className="term-drawer" aria-label={drawer === "snippets" ? "Snippets" : "History"}>
            <div className="term-drawer-head">
              <div className="term-drawer-tabs" role="tablist">
                <button
                  type="button"
                  role="tab"
                  aria-selected={drawer === "snippets"}
                  className={`term-drawer-tab${drawer === "snippets" ? " is-active" : ""}`}
                  onClick={() => setDrawer("snippets")}
                >
                  Snippets
                </button>
                <button
                  type="button"
                  role="tab"
                  aria-selected={drawer === "history"}
                  className={`term-drawer-tab${drawer === "history" ? " is-active" : ""}`}
                  onClick={() => setDrawer("history")}
                >
                  History
                </button>
              </div>
              <button
                type="button"
                className="term-tab-close"
                aria-label="Close panel"
                onClick={() => {
                  setDrawer("closed");
                  termRef.current?.focus();
                }}
              >
                ×
              </button>
            </div>

            {drawer === "snippets" ? (
              <div className="term-drawer-body">
                <div className="term-drawer-toolbar">
                  <button
                    type="button"
                    className="gu-btn-primary gu-btn-sm"
                    onClick={() => setAddingSnippet((v) => !v)}
                  >
                    {addingSnippet ? "Cancel" : "Add snippet"}
                  </button>
                </div>

                {addingSnippet && (
                  <form className="term-snippet-form" onSubmit={(ev) => void handleSaveSnippet(ev)}>
                    <input
                      className="term-field-input"
                      placeholder="Title (e.g. Recent commits)"
                      value={snippetTitle}
                      onChange={(ev) => setSnippetTitle(ev.target.value)}
                      required
                    />
                    <input
                      className="term-field-input is-mono"
                      placeholder="Command (e.g. git log -n 10 --oneline)"
                      value={snippetCmd}
                      onChange={(ev) => setSnippetCmd(ev.target.value)}
                      required
                    />
                    <input
                      className="term-field-input"
                      placeholder="Short note (optional)"
                      value={snippetDesc}
                      onChange={(ev) => setSnippetDesc(ev.target.value)}
                    />
                    <button
                      type="submit"
                      className="gu-btn-primary gu-btn-sm"
                      disabled={savingSnippet || !snippetTitle.trim() || !snippetCmd.trim()}
                    >
                      {savingSnippet ? "Saving..." : "Save snippet"}
                    </button>
                  </form>
                )}

                {snippets.length === 0 ? (
                  <div className="term-empty">No snippets saved yet.</div>
                ) : (
                  snippets.map((item) => (
                    <div key={item.id} className="term-item-card">
                      <div className="term-item-top">
                        <span className="term-item-title">{item.title}</span>
                        <button
                          type="button"
                          className="term-mini-btn is-danger"
                          onClick={() => void handleDeleteSnippet(item.id)}
                          aria-label={`Delete ${item.title}`}
                        >
                          Delete
                        </button>
                      </div>
                      <code className="term-item-cmd" title={item.cmd}>
                        {item.cmd}
                      </code>
                      {item.description && (
                        <span className="term-item-desc">{item.description}</span>
                      )}
                      <div className="term-item-foot">
                        <span />
                        <div className="term-item-actions">
                          <button
                            type="button"
                            className="term-mini-btn"
                            onClick={() => handleInsertCommand(item.cmd)}
                          >
                            Insert
                          </button>
                          <button
                            type="button"
                            className="term-mini-btn is-primary"
                            onClick={() => void handleRunCommandNow(item.cmd)}
                          >
                            Run
                          </button>
                        </div>
                      </div>
                    </div>
                  ))
                )}
              </div>
            ) : (
              <div className="term-drawer-body">
                <div className="term-drawer-toolbar">
                  <input
                    className="term-drawer-search"
                    placeholder="Filter history..."
                    value={historySearch}
                    onChange={(ev) => setHistorySearch(ev.target.value)}
                  />
                  {history.length > 0 && (
                    <button
                      type="button"
                      className="term-mini-btn is-danger"
                      onClick={() => void handleClearHistory()}
                    >
                      Clear
                    </button>
                  )}
                </div>

                {filteredHistory.length === 0 ? (
                  <div className="term-empty">
                    {history.length === 0 ? "No commands run yet." : "No matching commands."}
                  </div>
                ) : (
                  filteredHistory.map((item) => {
                    const code = typeof item.exitCode === "number" ? item.exitCode : 0;
                    const dur = formatDuration(item.durationMs);
                    return (
                      <div key={item.id} className="term-item-card">
                        <div className="term-item-top">
                          <span className={`term-badge ${code === 0 ? "is-ok" : "is-err"}`}>
                            {code}
                          </span>
                          <span className="term-item-desc">
                            {formatShortPath(item.cwd || "", homeDir)}
                            {dur ? ` · ${dur}` : ""}
                          </span>
                        </div>
                        <code className="term-item-cmd" title={item.cmd}>
                          {item.cmd}
                        </code>
                        <div className="term-item-foot">
                          <span />
                          <div className="term-item-actions">
                            <button
                              type="button"
                              className="term-mini-btn"
                              onClick={() => handleInsertCommand(item.cmd)}
                            >
                              Insert
                            </button>
                            <button
                              type="button"
                              className="term-mini-btn is-primary"
                              onClick={() => void handleRunCommandNow(item.cmd)}
                            >
                              Run
                            </button>
                          </div>
                        </div>
                      </div>
                    );
                  })
                )}
              </div>
            )}
          </aside>
          </>
        )}
      </div>

      <AppToaster position="bottom-right" />
    </div>
  );
}
