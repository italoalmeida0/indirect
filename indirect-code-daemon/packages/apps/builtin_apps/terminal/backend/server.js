import { createApp } from "indirect:app";

const app = createApp();

const tabsCol = app.db.collection("tabs");
const historyCol = app.db.collection("history");
const snippetsCol = app.db.collection("snippets");

const MAX_HISTORY = 250;
const SEEDED_KEY = "terminal_seeded_snippets_v1";

const STARTER_SNIPPETS = [
  {
    title: "List files",
    cmd: "ls -la",
    description: "List all files and folders with details",
  },
  {
    title: "Folder tree",
    cmd: "find . -maxdepth 2",
    description: "Inspect directory layout two levels deep",
  },
  {
    title: "Disk usage",
    cmd: "du -sh *",
    description: "Summarize file and folder sizes here",
  },
  {
    title: "Environment",
    cmd: "env | sort",
    description: "Display sorted environment variables",
  },
  {
    title: "Git status",
    cmd: "git status -sb",
    description: "Check branch and working tree status",
  },
  {
    title: "Largest files",
    cmd: "du -ah . | sort -rh | head -n 15",
    description: "Show the 15 largest items in this folder",
  },
];

const BUILTIN_COMMANDS = [
  "ls", "cd", "pwd", "cat", "head", "tail", "grep", "find",
  "wc", "sort", "uniq", "cut", "tr", "sed", "awk", "echo",
  "printf", "mkdir", "touch", "cp", "mv", "rm", "stat", "du",
  "df", "uname", "whoami", "env", "date", "jq", "base64",
  "sha256sum", "tar", "gzip", "zip", "unzip", "diff", "tree",
  "which", "git", "clear", "help",
];

const GIT_SUBCOMMANDS = [
  "status", "diff", "log", "branch", "checkout", "switch",
  "commit", "add", "pull", "push", "fetch", "stash",
];

function getHomeDir() {
  const home = app.files.homeDir();
  if (home && home.trim()) return home.trim();
  const dataDir = app.files.appDataDir();
  return dataDir && dataDir.trim() ? dataDir.trim() : ".";
}

function normalizePathSlashes(p) {
  const s = String(p || "").trim().replace(/\\/g, "/");
  if (!s) return "";
  if (/^\/+$/.test(s)) return "/";
  if (/^[A-Za-z]:\/+$/.test(s)) return s.slice(0, 2) + "/";
  return s.replace(/\/+$/, "") || "/";
}

function isSamePath(a, b) {
  const na = normalizePathSlashes(a);
  const nb = normalizePathSlashes(b);
  if (!na || !nb) return na === nb;
  if (/^[A-Za-z]:/.test(na) && /^[A-Za-z]:/.test(nb)) {
    return na.toLowerCase() === nb.toLowerCase();
  }
  return na === nb;
}

function shortFolderTitle(dir, homeDir) {
  const raw = String(dir || "").trim();
  if (!raw) return "~";
  if (homeDir && isSamePath(raw, homeDir)) return "~";
  const norm = raw.replace(/\\/g, "/");
  if (norm === "/") return "/";
  if (/^[A-Za-z]:\/?$/.test(norm)) return norm.slice(0, 2) + "/";
  const trimmed = norm.replace(/\/+$/, "");
  const idx = trimmed.lastIndexOf("/");
  return idx >= 0 ? trimmed.slice(idx + 1) || "/" : trimmed;
}

function joinFsPath(base, rel) {
  const rawBase = String(base || "").trim();
  const rawRel = String(rel || "");
  if (!rawBase) return rawRel || "/";
  if (/^\/+$/.test(rawBase)) {
    const cleanRel = rawRel.replace(/^[\\/]+/, "").replace(/\\/g, "/");
    return cleanRel ? "/" + cleanRel : "/";
  }
  if (/^[A-Za-z]:[\\/]+$/.test(rawBase)) {
    const sep = rawBase.includes("\\") ? "\\" : "/";
    const root = rawBase.slice(0, 2) + sep;
    const cleanRel = rawRel.replace(/^[\\/]+/, "").replace(/[\\/]+/g, sep);
    return cleanRel ? root + cleanRel : root;
  }
  const b = rawBase.replace(/[\\/]+$/, "");
  const r = rawRel.replace(/^[\\/]+/, "");
  if (!b) return r || "/";
  if (!r) return b;
  const sep = b.includes("\\") && !b.includes("/") ? "\\" : "/";
  return `${b}${sep}${r.replace(/[\\/]+/g, sep)}`;
}

async function isAccessibleDir(dirPath) {
  if (!dirPath) return false;
  try {
    const st = await app.files.stat(dirPath);
    return Boolean(st && st.exists && st.isDir);
  } catch {
    return false;
  }
}

let seedSnippetsInFlight = null;

async function ensureStarterSnippets() {
  if (seedSnippetsInFlight) {
    return await seedSnippetsInFlight;
  }
  seedSnippetsInFlight = (async () => {
    const seeded = await app.db.get(SEEDED_KEY);
    if (seeded) return;
    const existing = await snippetsCol.find({ limit: 1 });
    if (!Array.isArray(existing) || existing.length === 0) {
      const baseTime = Date.now();
      for (let i = 0; i < STARTER_SNIPPETS.length; i++) {
        const s = STARTER_SNIPPETS[i];
        await snippetsCol.put(`starter-${i + 1}`, {
          title: s.title,
          cmd: s.cmd,
          description: s.description,
          createdAt: baseTime + i,
        });
      }
    }
    await app.db.set(SEEDED_KEY, true);
  })();
  try {
    await seedSnippetsInFlight;
  } finally {
    seedSnippetsInFlight = null;
  }
}

let ensureTabInFlight = null;

async function ensureAtLeastOneTab(homeDir) {
  if (ensureTabInFlight) {
    return await ensureTabInFlight;
  }
  ensureTabInFlight = (async () => {
    let tabs = await tabsCol.find({ sortField: "createdAt", sortDesc: false, limit: 50 });
    if (!Array.isArray(tabs) || tabs.length === 0) {
      const now = Date.now();
      const created = await tabsCol.put("tab-default", {
        title: shortFolderTitle(homeDir, homeDir),
        cwd: homeDir,
        prevCwd: "",
        customTitle: false,
        createdAt: now,
        updatedAt: now,
      });
      tabs = [created];
    }
    return tabs;
  })();
  try {
    return await ensureTabInFlight;
  } finally {
    ensureTabInFlight = null;
  }
}

async function pruneHistoryIfNeeded() {
  const total = await historyCol.count();
  if (total <= MAX_HISTORY) return;
  const excess = total - MAX_HISTORY;
  const oldest = await historyCol.find({
    sortField: "createdAt",
    sortDesc: false,
    limit: excess,
  });
  if (Array.isArray(oldest) && oldest.length > 0) {
    await historyCol.batch(oldest.map((doc) => ({ op: "remove", id: doc.id })));
  }
}

const SHELL_META_RE = /[\s$`;|&()"'\\*?[\]<>]/;

function shellQuoteCandidate(rawPath, openQuote) {
  if (openQuote === "'") {
    return "'" + rawPath.replace(/'/g, "'\\''") + "'";
  }
  if (openQuote === '"') {
    return '"' + rawPath.replace(/(["\\$`])/g, "\\$1") + '"';
  }
  if (!SHELL_META_RE.test(rawPath)) {
    return rawPath;
  }
  return "'" + rawPath.replace(/'/g, "'\\''") + "'";
}

function parseCompletionContext(line, isWin) {
  let quote = "";
  let escaped = false;
  let segStart = 0;
  for (let i = 0; i < line.length; i++) {
    const ch = line[i];
    if (escaped) {
      escaped = false;
      continue;
    }
    if (ch === "\\" && quote !== "'" && !isWin) {
      escaped = true;
      continue;
    }
    if (quote) {
      if (ch === quote) quote = "";
      continue;
    }
    if (ch === "'" || ch === '"') {
      quote = ch;
      continue;
    }
    if (ch === ";" || ch === "|" || ch === "&") {
      segStart = i + 1;
    }
  }

  const segment = line.slice(segStart);
  const tokens = [];
  let cur = "";
  let inToken = false;
  let openQuote = "";
  escaped = false;

  for (let i = 0; i < segment.length; i++) {
    const ch = segment[i];
    if (escaped) {
      cur += ch;
      inToken = true;
      escaped = false;
      continue;
    }
    if (openQuote === "'") {
      if (ch === "'") {
        openQuote = "";
      } else {
        cur += ch;
      }
      inToken = true;
      continue;
    }
    if (openQuote === '"') {
      if (
        ch === "\\" &&
        i + 1 < segment.length &&
        (segment[i + 1] === '"' || segment[i + 1] === "$" || segment[i + 1] === "`" || (!isWin && segment[i + 1] === "\\"))
      ) {
        escaped = true;
        inToken = true;
        continue;
      }
      if (ch === '"') {
        openQuote = "";
      } else {
        cur += ch;
      }
      inToken = true;
      continue;
    }
    if (ch === "\\" && !isWin) {
      escaped = true;
      inToken = true;
      continue;
    }
    if (ch === "'" || ch === '"') {
      openQuote = ch;
      inToken = true;
      continue;
    }
    if (/\s/.test(ch)) {
      if (inToken) {
        tokens.push(cur);
        cur = "";
        inToken = false;
      }
      continue;
    }
    cur += ch;
    inToken = true;
  }

  const endsWithSpace = !inToken && /\s$/.test(segment);
  if (inToken) {
    tokens.push(cur);
  }
  const activeToken = endsWithSpace ? "" : (tokens.length > 0 ? tokens[tokens.length - 1] : "");
  const isCommandPosition =
    !openQuote && (tokens.length === 0 || (tokens.length === 1 && !endsWithSpace));
  const cmdName = tokens.length > 0 ? tokens[0] : "";
  return { tokens, activeToken, openQuote, endsWithSpace, isCommandPosition, cmdName };
}

function isAIFormatFallbackError(err) {
  if (!err) return false;
  if (err instanceof SyntaxError) return true;
  const code = typeof err.code === "string" ? err.code : "";
  if (
    code === "EACCES" ||
    code === "ECONFIG" ||
    code === "HTTP_401" ||
    code === "HTTP_403" ||
    code === "HTTP_429"
  ) {
    return false;
  }
  const msg = err.message ? String(err.message) : String(err);
  if (/EACCES|ECONFIG|not configured|not granted|unauthorized|forbidden|invalid api key|authentication/i.test(msg)) {
    return false;
  }
  if (code === "HTTP_400" && /response_format|json_object|json mode/i.test(msg)) {
    return true;
  }
  return /json|unexpected token|unexpected end|syntaxerror/i.test(msg);
}

function formatAIError(err) {
  const code = err && typeof err.code === "string" ? err.code : "";
  const msg = err && err.message ? String(err.message) : String(err || "");
  if (code === "EACCES" || /EACCES|not granted/i.test(msg)) {
    return "AI capability is disabled for Terminal. Enable AI access in app settings.";
  }
  if (code === "ECONFIG" || /not configured/i.test(msg)) {
    return "AI is not configured on this daemon. Configure a gateway and model in settings.";
  }
  if (code === "HTTP_401" || code === "HTTP_403" || /unauthorized|forbidden|invalid api key/i.test(msg)) {
    return "AI request was rejected due to authentication or permissions.";
  }
  return msg || "Could not generate a command right now.";
}

app.rpc("getState", async () => {
  const homeDir = getHomeDir();
  await ensureStarterSnippets();
  const [tabs, history, snippets] = await Promise.all([
    ensureAtLeastOneTab(homeDir),
    historyCol.find({ sortField: "createdAt", sortDesc: true, limit: MAX_HISTORY }),
    snippetsCol.find({ sortField: "createdAt", sortDesc: false, limit: 200 }),
  ]);
  return {
    homeDir,
    tabs: Array.isArray(tabs) ? tabs : [],
    history: Array.isArray(history) ? history : [],
    snippets: Array.isArray(snippets) ? snippets : [],
  };
});

app.rpc("createTab", async (payload) => {
  const homeDir = getHomeDir();
  const reqCwd = payload && typeof payload.cwd === "string" ? payload.cwd.trim() : "";
  let cwd = reqCwd || homeDir;
  if (!(await isAccessibleDir(cwd))) {
    cwd = homeDir;
  }
  const custom = payload && typeof payload.title === "string" && payload.title.trim().length > 0;
  const title = custom ? payload.title.trim().slice(0, 60) : shortFolderTitle(cwd, homeDir);
  const now = Date.now();
  const tab = await tabsCol.insert({
    title,
    cwd,
    prevCwd: "",
    customTitle: Boolean(custom),
    createdAt: now,
    updatedAt: now,
  });
  return { tab };
});

app.rpc("closeTab", async (payload) => {
  const tabId = payload && typeof payload.tabId === "string" ? payload.tabId.trim() : "";
  if (!tabId) throw new Error("tabId is required");
  await tabsCol.remove(tabId);
  return { ok: true, tabId };
});

app.rpc("renameTab", async (payload) => {
  const tabId = payload && typeof payload.tabId === "string" ? payload.tabId.trim() : "";
  const title = payload && typeof payload.title === "string" ? payload.title.trim().slice(0, 60) : "";
  if (!tabId) throw new Error("tabId is required");
  if (!title) throw new Error("title is required");
  const existing = await tabsCol.get(tabId);
  if (!existing) throw new Error("Tab not found");
  const tab = await tabsCol.update(tabId, {
    title,
    customTitle: true,
    updatedAt: Date.now(),
  });
  return { tab };
});

app.rpc("exec", async (payload, ctx) => {
  const homeDir = getHomeDir();
  const tabId = payload && typeof payload.tabId === "string" ? payload.tabId.trim() : "";
  const rawCmd = payload && typeof payload.cmd === "string" ? payload.cmd : "";
  const normalizedCmd = rawCmd.replace(/\r\n?/g, "\n");
  const trimmedCmd = normalizedCmd.trim();
  if (!trimmedCmd) {
    throw new Error("Command cannot be empty");
  }

  const tabDoc = tabId ? await tabsCol.get(tabId) : null;
  let workDir =
    (payload && typeof payload.cwd === "string" && payload.cwd.trim()) ||
    (tabDoc && typeof tabDoc.cwd === "string" && tabDoc.cwd.trim()) ||
    homeDir;
  if (!(await isAccessibleDir(workDir))) {
    workDir = homeDir;
  }

  const prevCwd = tabDoc && typeof tabDoc.prevCwd === "string" ? tabDoc.prevCwd : "";
  const cols = Number(payload && payload.cols) > 0 ? Math.min(500, Math.floor(Number(payload.cols))) : 80;
  const rows = Number(payload && payload.rows) > 0 ? Math.min(200, Math.floor(Number(payload.rows))) : 24;

  const env = {
    HOME: homeDir,
    TERM: "xterm-256color",
    COLUMNS: String(cols),
    LINES: String(rows),
  };
  if (prevCwd) env.OLDPWD = prevCwd;

  const startedAt = Date.now();
  let runRes;
  try {
    runRes = await app.shell.run(normalizedCmd, {
      cwd: workDir,
      timeoutMs: 120000,
      env,
      callId: ctx && ctx.callId ? String(ctx.callId) : "",
    });
  } catch (e) {
    const durationMs = Date.now() - startedAt;
    const errMsg = e && e.message ? String(e.message) : String(e);
    return {
      stdout: "",
      stderr: errMsg + "\n",
      exitCode: 1,
      durationMs,
      cwd: workDir,
      timedOut: false,
      tab: tabDoc || null,
      historyItem: null,
    };
  }
  const durationMs = Date.now() - startedAt;

  const stdout = runRes && typeof runRes.stdout === "string" ? runRes.stdout : "";
  const stderr = runRes && typeof runRes.stderr === "string" ? runRes.stderr : "";
  const exitCode = runRes && typeof runRes.exitCode === "number" ? runRes.exitCode : 0;
  const timedOut = Boolean(runRes && runRes.timedOut);

  const reportedCwd = runRes && typeof runRes.cwd === "string" ? runRes.cwd.trim() : "";
  let nextCwd = reportedCwd || workDir;
  if (nextCwd !== workDir && !(await isAccessibleDir(nextCwd))) {
    nextCwd = workDir;
  }

  if (ctx && ctx.stream && typeof ctx.emit === "function") {
    if (stdout) ctx.emit(stdout);
    if (stderr) ctx.emit(stderr);
  }

  let updatedTab = tabDoc;
  if (tabDoc) {
    const patch = {
      cwd: nextCwd,
      updatedAt: Date.now(),
    };
    if (!isSamePath(nextCwd, workDir)) {
      patch.prevCwd = workDir;
      if (!tabDoc.customTitle) {
        patch.title = shortFolderTitle(nextCwd, homeDir);
      }
    }
    try {
      updatedTab = await tabsCol.update(tabDoc.id, patch);
    } catch {
      // Tab may have been closed while the command was running; keep stdout & history intact.
      updatedTab = null;
    }
  }

  const historyItem = await historyCol.insert({
    cmd: trimmedCmd,
    cwd: workDir,
    exitCode,
    durationMs,
    createdAt: Date.now(),
  });
  await pruneHistoryIfNeeded();

  return {
    stdout,
    stderr,
    exitCode,
    durationMs,
    cwd: nextCwd,
    timedOut,
    tab: updatedTab,
    historyItem,
  };
});

app.rpc("complete", async (payload) => {
  const homeDir = getHomeDir();
  const workDir =
    (payload && typeof payload.cwd === "string" && payload.cwd.trim()) || homeDir;
  const line = payload && typeof payload.line === "string" ? payload.line : "";
  const isWin = /^[A-Za-z]:[\\/]/.test(workDir) || /^[A-Za-z]:[\\/]/.test(homeDir);

  const { tokens, activeToken, openQuote, endsWithSpace, isCommandPosition, cmdName } =
    parseCompletionContext(line, isWin);

  const results = new Set();

  // 1. Command completion (when completing the first word without path separators)
  if (isCommandPosition && !activeToken.includes("/") && !activeToken.includes("\\")) {
    for (const cmd of BUILTIN_COMMANDS) {
      if (cmd.startsWith(activeToken)) results.add(cmd);
    }
  }

  // 2. Git subcommand completion
  const isGitSubcommand =
    !openQuote &&
    cmdName === "git" &&
    ((tokens.length === 1 && endsWithSpace) || (tokens.length === 2 && !endsWithSpace));
  if (isGitSubcommand && !activeToken.includes("/") && !activeToken.includes("\\")) {
    for (const sub of GIT_SUBCOMMANDS) {
      if (sub.startsWith(activeToken)) results.add(sub);
    }
  }

  // 3. Real filesystem path completion in workDir (including nested subdirectories & quoted partials)
  if (
    !isCommandPosition ||
    openQuote !== "" ||
    activeToken.includes("/") ||
    activeToken.includes("\\") ||
    activeToken.startsWith(".")
  ) {
    const lastSepIdx = Math.max(activeToken.lastIndexOf("/"), activeToken.lastIndexOf("\\"));
    const dirPrefixRaw = lastSepIdx >= 0 ? activeToken.slice(0, lastSepIdx + 1) : "";
    const namePrefix = lastSepIdx >= 0 ? activeToken.slice(lastSepIdx + 1) : activeToken;
    const userSep =
      dirPrefixRaw.includes("\\") && !dirPrefixRaw.includes("/")
        ? "\\"
        : (lastSepIdx >= 0 && activeToken[lastSepIdx] === "\\" ? "\\" : "/");

    let searchDir = workDir;
    if (dirPrefixRaw) {
      const dirNorm = dirPrefixRaw.replace(/\\/g, "/");
      if (dirNorm === "~/" || dirNorm.startsWith("~/")) {
        const sub = dirNorm.slice(2);
        searchDir = sub ? joinFsPath(homeDir, sub) : homeDir;
      } else if (dirNorm.startsWith("/") || /^[A-Za-z]:\//.test(dirNorm)) {
        searchDir = dirPrefixRaw;
      } else {
        searchDir = joinFsPath(workDir, dirPrefixRaw);
      }
    }

    try {
      const entries = await app.files.listDir(searchDir, { limit: 400 });
      const onlyDirs = cmdName === "cd";
      const showHidden = namePrefix.startsWith(".");
      const namePrefixCmp = isWin ? namePrefix.toLowerCase() : namePrefix;
      if (Array.isArray(entries)) {
        for (const entry of entries) {
          if (!entry || typeof entry.name !== "string") continue;
          if (!showHidden && entry.name.startsWith(".")) continue;
          if (onlyDirs && !entry.isDir) continue;
          const entryCmp = isWin ? entry.name.toLowerCase() : entry.name;
          if (entryCmp.startsWith(namePrefixCmp)) {
            const rawCandidate = dirPrefixRaw + entry.name + (entry.isDir ? userSep : "");
            results.add(shellQuoteCandidate(rawCandidate, openQuote));
          }
        }
      }
    } catch {
      // Unreadable or non-existent target directory simply returns no path candidates.
    }
  }

  const candidates = Array.from(results).sort((a, b) => a.localeCompare(b)).slice(0, 200);
  return { candidates };
});

app.rpc("saveSnippet", async (payload) => {
  const title = payload && typeof payload.title === "string" ? payload.title.trim().slice(0, 80) : "";
  const cmd = payload && typeof payload.cmd === "string" ? payload.cmd.trim().slice(0, 1000) : "";
  const description =
    payload && typeof payload.description === "string" ? payload.description.trim().slice(0, 200) : "";
  if (!title) throw new Error("Snippet title is required");
  if (!cmd) throw new Error("Snippet command is required");
  const snippet = await snippetsCol.insert({
    title,
    cmd,
    description,
    createdAt: Date.now(),
  });
  return { snippet };
});

app.rpc("deleteSnippet", async (payload) => {
  const id = payload && typeof payload.id === "string" ? payload.id.trim() : "";
  if (!id) throw new Error("Snippet id is required");
  await snippetsCol.remove(id);
  return { ok: true, id };
});

app.rpc("clearHistory", async () => {
  const all = await historyCol.find({ limit: 500 });
  if (Array.isArray(all) && all.length > 0) {
    await historyCol.batch(all.map((doc) => ({ op: "remove", id: doc.id })));
  }
  return { ok: true };
});

app.rpc("aiSuggest", async (payload) => {
  const prompt = payload && typeof payload.prompt === "string" ? payload.prompt.trim() : "";
  const cwd = payload && typeof payload.cwd === "string" ? payload.cwd.trim() : getHomeDir();
  if (!prompt) throw new Error("Describe the command you want to generate");

  const system =
    "You are a concise command-line assistant. Given a user request and current working directory, " +
    "return a JSON object with exactly two string keys: " +
    '"command" (a single safe, portable POSIX shell command line with no markdown fences) and ' +
    '"explanation" (one clear sentence explaining what it does). ' +
    "Prefer standard utilities (ls, find, grep, du, head, tail, sort, wc, stat, git, tar, jq, sed, awk).";

  const userMsg = `Current directory: ${cwd}\nRequest: ${prompt}`;

  try {
    const res = await app.ai.json({ system, prompt: userMsg, temperature: 0.1, maxTokens: 280 });
    const command = res && typeof res.command === "string" ? res.command.trim() : "";
    const explanation = res && typeof res.explanation === "string" ? res.explanation.trim() : "";
    if (command) {
      return {
        command,
        explanation: explanation || "Suggested command for your request.",
      };
    }
  } catch (err) {
    if (!isAIFormatFallbackError(err)) {
      throw new Error(formatAIError(err), { cause: err });
    }
    // Fallback to plain completion only on JSON/format parse errors.
  }

  try {
    const raw = await app.ai.complete({
      system:
        "Reply with ONLY a single portable shell command on the first line, followed by a brief one-line explanation on the second line. No markdown code fences.",
      prompt: userMsg,
      temperature: 0.1,
      maxTokens: 200,
    });
    const lines = String(raw || "")
      .replace(/^```[a-z]*\r?\n?/i, "")
      .replace(/\r?\n?```$/i, "")
      .split(/\r?\n/)
      .map((l) => l.trim())
      .filter(Boolean);
    const command = (lines[0] || "").replace(/^\$\s+/, "").trim();
    const explanation = lines.slice(1).join(" ").trim() || "Suggested command for your request.";
    if (command) {
      return { command, explanation };
    }
  } catch (e) {
    throw new Error(formatAIError(e), { cause: e });
  }

  throw new Error("Could not generate a command for that request");
});

export default app;
