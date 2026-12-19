import { beforeAll, describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import { join } from "node:path";
import { createRoot, createSignal } from "solid-js";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import type { DaemonCommand, SecretEntry } from "../web/src/indirect-code/daemon-protocol";
import type { PendingApproval, PluginsRouteState } from "../web/src/indirect-code/types";
import {
  formatRawSecretsText,
  formatSecretPlaceholder,
  normalizeSecretName,
  parseRawSecretsText,
} from "../web/src/indirect-code/utils/secrets";
import { createPlugins } from "../web/src/indirect-code/hooks/usePlugins";
import { normalizePendingApproval } from "../web/src/indirect-code/hooks/useTranscript";
import { normalizePermissionCapability } from "../web/src/indirect-code/utils/settingsValidation";

const ROOT = join(import.meta.dir, "..");
const readWeb = (rel: string) => readFileSync(join(ROOT, rel), "utf8");

describe("secrets pure codec & strict ASCII SCREAMING_SNAKE_CASE validation", () => {
  test("normalizeSecretName auto-converts valid ASCII formats to SCREAMING_SNAKE_CASE", () => {
    expect(normalizeSecretName("myApiKey")).toEqual({ ok: true, name: "MY_API_KEY" });
    expect(normalizeSecretName("my-api-key")).toEqual({ ok: true, name: "MY_API_KEY" });
    expect(normalizeSecretName("my api key")).toEqual({ ok: true, name: "MY_API_KEY" });
    expect(normalizeSecretName("stripe.secret")).toEqual({ ok: true, name: "STRIPE_SECRET" });
    expect(normalizeSecretName("stripe.secretKey")).toEqual({ ok: true, name: "STRIPE_SECRET_KEY" });
    expect(normalizeSecretName("openAIKey")).toEqual({ ok: true, name: "OPEN_AI_KEY" });
    expect(normalizeSecretName("openAI_key")).toEqual({ ok: true, name: "OPEN_AI_KEY" });
    expect(normalizeSecretName("XMLHttpRequest")).toEqual({ ok: true, name: "XML_HTTP_REQUEST" });
    expect(normalizeSecretName("api2Key")).toEqual({ ok: true, name: "API2_KEY" });
    expect(normalizeSecretName("  ALREADY_SCREAMING_123  ")).toEqual({
      ok: true,
      name: "ALREADY_SCREAMING_123",
    });
    expect(normalizeSecretName("___my--api..key___")).toEqual({ ok: true, name: "MY_API_KEY" });
  });

  test("normalizeSecretName strictly rejects accents, Unicode, emojis, control chars, leading digits, empty, and >128 chars", () => {
    for (const bad of ["café", "chave_ç", "ação", "über_key", "🔑_KEY", "API_🔥", "KEY\x07"]) {
      const res = normalizeSecretName(bad);
      expect(res.ok).toBe(false);
      if (!res.ok) expect(res.error).toContain("ASCII");
    }

    for (const empty of ["", "   ", "\t\n"]) {
      const res = normalizeSecretName(empty);
      expect(res.ok).toBe(false);
      if (!res.ok) expect(res.error.toLowerCase()).toContain("required");
    }

    for (const badPunct of ["MY$KEY", "MY/KEY", "MY@KEY", "MY=KEY", "MY:KEY"]) {
      const res = normalizeSecretName(badPunct);
      expect(res.ok).toBe(false);
    }

    for (const badLead of ["123_KEY", "9api", "0_TOKEN"]) {
      const res = normalizeSecretName(badLead);
      expect(res.ok).toBe(false);
      if (!res.ok) expect(res.error).toContain("start with an ASCII letter");
    }

    expect(normalizeSecretName("___").ok).toBe(false);
    expect(normalizeSecretName("A".repeat(128))).toEqual({ ok: true, name: "A".repeat(128) });
    const tooLong = normalizeSecretName("A".repeat(129));
    expect(tooLong.ok).toBe(false);
    if (!tooLong.ok) expect(tooLong.error).toContain("128");
  });

  test("formatSecretPlaceholder emits exact $[SECRET:NAME]$ syntax", () => {
    expect(formatSecretPlaceholder("MY_API_KEY")).toBe("$[SECRET:MY_API_KEY]$");
    expect(formatSecretPlaceholder("STRIPE_TOKEN")).toBe("$[SECRET:STRIPE_TOKEN]$");
  });

  test("parseRawSecretsText & formatRawSecretsText round-trip NAME=VALUE (auto) and NAME:VALUE (ask) losslessly", () => {
    const entries: SecretEntry[] = [
      { name: "OPENAI_API_KEY", value: "sk-live-abc123", ask: false },
      { name: "PROD_DEPLOY_TOKEN", value: "tok_super_secret", ask: true },
      { name: "DATABASE_URL", value: "https://a:b@host?x=1&y=2", ask: false },
      { name: "PROD_DB", value: "postgres://user:pass@db.internal:5432/app?sslmode=require", ask: true },
      { name: "BASE64_CERT", value: "abc123==", ask: false },
      { name: "SPACED_SECRET", value: "  keep leading and trailing  ", ask: true },
    ];

    const formatted = formatRawSecretsText(entries);
    expect(formatted).toBe(
      [
        "OPENAI_API_KEY=sk-live-abc123",
        "PROD_DEPLOY_TOKEN:tok_super_secret",
        "DATABASE_URL=https://a:b@host?x=1&y=2",
        "PROD_DB:postgres://user:pass@db.internal:5432/app?sslmode=require",
        "BASE64_CERT=abc123==",
        "SPACED_SECRET:  keep leading and trailing  ",
      ].join("\n"),
    );

    const parsed = parseRawSecretsText(formatted);
    expect(parsed).toEqual({ ok: true, entries });
  });

  test("parseRawSecretsText skips comments and blank lines, normalizes ASCII keys, and handles CRLF", () => {
    const raw = [
      "# Vault comments are ignored",
      "",
      "   # Indented comment",
      "my-api-key=https://user:pass@api.example.com?token=abc==",
      "  openAIKey:secret:with:colons=and=equals",
      "   ",
    ].join("\r\n");

    const parsed = parseRawSecretsText(raw);
    expect(parsed).toEqual({
      ok: true,
      entries: [
        {
          name: "MY_API_KEY",
          value: "https://user:pass@api.example.com?token=abc==",
          ask: false,
        },
        {
          name: "OPEN_AI_KEY",
          value: "secret:with:colons=and=equals",
          ask: true,
        },
      ],
    });
  });

  test("parseRawSecretsText reports exact line-numbered errors for missing delimiter, non-ASCII keys, and duplicate normalized keys", () => {
    const raw = [
      "GOOD_KEY=val1",
      "missing_delimiter_line",
      "café=val2",
      "chave_ç:val3",
      "my-dup-key=first",
      "MY_DUP_KEY:second",
    ].join("\n");

    const parsed = parseRawSecretsText(raw);
    expect(parsed.ok).toBe(false);
    if (!parsed.ok) {
      expect(parsed.errors.length).toBe(4);
      expect(parsed.errors[0]).toEqual({
        line: 2,
        message: "Expected NAME=VALUE (auto) or NAME:VALUE (ask)",
      });
      expect(parsed.errors[1]?.line).toBe(3);
      expect(parsed.errors[1]?.message).toContain("ASCII");
      expect(parsed.errors[2]?.line).toBe(4);
      expect(parsed.errors[2]?.message).toContain("ASCII");
      expect(parsed.errors[3]?.line).toBe(6);
      expect(parsed.errors[3]?.message).toContain("Duplicate secret");
      expect(parsed.errors[3]?.message).toContain("MY_DUP_KEY");
      expect(parsed.errors[3]?.message).toContain("line 5");
    }
  });
});

describe("createPlugins encrypted secrets vault RPC lifecycle & cross-tab sync", () => {
  test("handles config badge counts, setup, unlock, save, change password, lock, reset, offline errors, and host switch wipe", async () => {
    let disposeRoot!: () => void;
    const sent: DaemonCommand[] = [];
    const toasts: Array<{ message: string; kind?: "ok" | "err" }> = [];

    await new Promise<void>((resolve, reject) => {
      createRoot((dispose) => {
        disposeRoot = dispose;
        (async () => {
          const [cfgConfigured, setCfgConfigured] = createSignal<boolean | undefined>(true);
          const [cfgLocked, setCfgLocked] = createSignal<boolean | undefined>(true);
          const [cfgCount, setCfgCount] = createSignal(0);

          const domain = createPlugins({
            send: (cmd) => sent.push(cmd),
            isOpen: () => true,
            isHostOnline: () => true,
            getHostId: () => "host-1",
            plugins: () => [],
            mcps: () => [],
            secretsConfigured: cfgConfigured,
            secretsLocked: cfgLocked,
            secretsCount: cfgCount,
            toast: (message, kind) => toasts.push({ message, kind }),
          });

          // Before opening Secrets tab, config mirror drives badge state immediately.
          expect(domain.secretsConfigured()).toBe(true);
          expect(domain.secretsLocked()).toBe(true);
          expect(domain.secretsCount()).toBe(0);

          // Wrong password on unlock rejects cleanly without unlocking.
          const badUnlockP = domain.unlockSecretsVault("wrong-pass");
          const badUnlockCmd = sent.at(-1) as Extract<DaemonCommand, { type: "secrets_unlock" }>;
          expect(badUnlockCmd.type).toBe("secrets_unlock");
          expect(badUnlockCmd.password).toBe("wrong-pass");
          domain.handleMessage({
            type: "secrets_data",
            hostId: "host-1",
            requestId: badUnlockCmd.requestId,
            configured: true,
            locked: true,
            error: "Incorrect vault password",
          });
          expect(await badUnlockP).toEqual({ ok: false, error: "Incorrect vault password" });
          expect(domain.secretsLocked()).toBe(true);

          // Correct password unlocks and populates decrypted secrets in memory.
          const unlockP = domain.unlockSecretsVault("correct-pass");
          const unlockCmd = sent.at(-1) as Extract<DaemonCommand, { type: "secrets_unlock" }>;
          domain.handleMessage({
            type: "secrets_data",
            hostId: "host-1",
            requestId: unlockCmd.requestId,
            configured: true,
            locked: false,
            secrets: [{ name: "API_KEY", value: "sk-123", ask: false }],
          });
          expect(await unlockP).toEqual({ ok: true, secrets: [{ name: "API_KEY", value: "sk-123", ask: false }] });
          expect(domain.secretsConfigured()).toBe(true);
          expect(domain.secretsLocked()).toBe(false);
          expect(domain.secretsCount()).toBe(1);
          expect(domain.secrets()).toEqual([{ name: "API_KEY", value: "sk-123", ask: false }]);

          // Save updated secrets.
          const saveP = domain.saveSecrets([
            { name: "API_KEY", value: "sk-123", ask: false },
            { name: "DEPLOY_KEY", value: "tok-999", ask: true },
          ]);
          const saveCmd = sent.at(-1) as Extract<DaemonCommand, { type: "set_secrets" }>;
          expect(saveCmd.type).toBe("set_secrets");
          domain.handleMessage({
            type: "secrets_data",
            hostId: "host-1",
            requestId: saveCmd.requestId,
            configured: true,
            locked: false,
            secrets: saveCmd.secrets,
          });
          expect((await saveP).ok).toBe(true);
          expect(domain.secretsCount()).toBe(2);

          // Change password keeps unlocked state and preserves secrets even if secrets omitted.
          const chgP = domain.changeSecretsPassword("correct-pass", "new-strong-pass");
          const chgCmd = sent.at(-1) as Extract<DaemonCommand, { type: "secrets_change_password" }>;
          expect(chgCmd.type).toBe("secrets_change_password");
          domain.handleMessage({
            type: "secrets_data",
            hostId: "host-1",
            requestId: chgCmd.requestId,
            configured: true,
            locked: false,
          });
          expect((await chgP).ok).toBe(true);
          expect(domain.secretsLocked()).toBe(false);
          expect(domain.secretsCount()).toBe(2);

          // Lock vault wipes RAM secrets immediately.
          const lockP = domain.lockSecretsVault();
          const lockCmd = sent.at(-1) as Extract<DaemonCommand, { type: "secrets_lock" }>;
          expect(lockCmd.type).toBe("secrets_lock");
          domain.handleMessage({
            type: "secrets_data",
            hostId: "host-1",
            requestId: lockCmd.requestId,
            configured: true,
            locked: true,
          });
          expect((await lockP).ok).toBe(true);
          expect(domain.secretsLocked()).toBe(true);
          expect(domain.secrets()).toEqual([]);
          expect(domain.secretsCount()).toBe(0);

          // Reset vault moves back to unconfigured.
          const resetP = domain.resetSecretsVault();
          const resetCmd = sent.at(-1) as Extract<DaemonCommand, { type: "secrets_reset" }>;
          expect(resetCmd.type).toBe("secrets_reset");
          domain.handleMessage({
            type: "secrets_data",
            hostId: "host-1",
            requestId: resetCmd.requestId,
            configured: false,
            locked: false,
          });
          expect((await resetP).ok).toBe(true);
          expect(domain.secretsConfigured()).toBe(false);
          expect(domain.secretsLocked()).toBe(false);

          // Setup new encrypted vault.
          const setupP = domain.setupSecretsVault("brand-new-pass");
          const setupCmd = sent.at(-1) as Extract<DaemonCommand, { type: "secrets_setup" }>;
          expect(setupCmd.type).toBe("secrets_setup");
          domain.handleMessage({
            type: "secrets_data",
            hostId: "host-1",
            requestId: setupCmd.requestId,
            configured: true,
            locked: false,
            secrets: [{ name: "FRESH", value: "v", ask: false }],
          });
          expect((await setupP).ok).toBe(true);
          expect(domain.secretsCount()).toBe(1);

          // Offline relay error settles fetch cleanly with user-friendly message.
          const offlineP = domain.fetchSecrets({ silent: true });
          const getCmd = sent.at(-1) as Extract<DaemonCommand, { type: "get_secrets" }>;
          domain.handleMessage({
            type: "error",
            hostId: "host-1",
            requestId: getCmd.requestId,
            replyTo: "get_secrets",
            message: "Remote host is offline",
          });
          expect(await offlineP).toBeNull();
          expect(domain.secretsError()).toContain("offline");

          // Unsolicited lock broadcast wipes RAM secrets immediately.
          domain.handleMessage({
            type: "secrets_data",
            hostId: "host-1",
            configured: true,
            locked: true,
          });
          expect(domain.secretsLocked()).toBe(true);
          expect(domain.secrets()).toEqual([]);

          // Host switch reset clears everything cleanly and falls back to config mirror.
          setCfgCount(0);
          setCfgConfigured(false);
          setCfgLocked(false);
          domain.reset();
          expect(domain.secrets()).toEqual([]);
          expect(domain.secretsLoaded()).toBe(false);
          expect(domain.secretsConfigured()).toBe(false);
          expect(toasts.some((t) => t.message.includes("Encrypted vault created"))).toBe(true);
        })().then(resolve, reject);
      });
    });

    disposeRoot();
  });
});

interface RenderSecretsSsrOpts {
  configured: boolean;
  locked: boolean;
  secrets?: SecretEntry[];
  secretsCount?: number;
  hostOnline?: boolean;
  initialMode?: "list" | "raw";
  initialPanel?: "add" | "change-password";
  tab?: PluginsRouteState["tab"];
}

describe("SecretsTab, PluginsView & secret ApprovalCard SSR rendering", () => {
  let renderSecretsTabSsr: (opts: RenderSecretsSsrOpts) => string;
  let renderPluginsViewSsr: (opts: RenderSecretsSsrOpts) => string;
  let renderSecretApprovalSsr: (approval: PendingApproval) => string;

  beforeAll(async () => {
    const virtualEntryPath = join(ROOT, "web/src/indirect-code/__ssr_secrets_ui_entry__.tsx");

    const buildRes = await Bun.build({
      entrypoints: [virtualEntryPath],
      target: "bun",
      format: "esm",
      plugins: [
        {
          name: "solid-ssr-secrets-ui",
          setup(build) {
            build.onResolve({ filter: /__ssr_secrets_ui_entry__\.tsx$/ }, () => ({
              path: virtualEntryPath,
            }));

            build.onLoad({ filter: /__ssr_secrets_ui_entry__\.tsx$/ }, async () => {
              const entryCode = `
                import { renderToString } from "solid-js/web";
                import { BackgroundCtx, PluginsCtx, RemoteCodeProvider } from "./ctx";
                import { SecretsTab } from "./components/plugins/SecretsTab";
                import { PluginsView } from "./components/plugins/PluginsView";
                import { ApprovalCard } from "./components/ApprovalCard";

                function makePluginsCtx(opts) {
                  const list = opts.secrets || [];
                  const count = opts.secretsCount ?? (opts.configured && !opts.locked ? list.length : 0);
                  return {
                    plugins: () => [],
                    mcps: () => [],
                    skills: () => ({}),
                    skillErrors: () => [],
                    skillFileErrors: () => [],
                    skillTemplates: () => [],
                    skillErrorCount: () => 0,
                    secrets: () => list,
                    secretsConfigured: () => opts.configured,
                    secretsLocked: () => opts.locked,
                    secretsCount: () => count,
                    secretsLoaded: () => true,
                    secretsLoading: () => false,
                    secretsSaving: () => false,
                    secretsError: () => "",
                    secretAddTrigger: () => 0,
                    fetchSecrets: async () => null,
                    setupSecretsVault: async () => ({ ok: true }),
                    unlockSecretsVault: async () => ({ ok: true }),
                    lockSecretsVault: async () => ({ ok: true }),
                    changeSecretsPassword: async () => ({ ok: true }),
                    resetSecretsVault: async () => ({ ok: true }),
                    saveSecrets: async () => ({ ok: true }),
                    refreshSecrets: async () => {},
                    requestAddSecret: () => {},
                    toast: () => {},
                    isPluginEnabled: () => false,
                    isPluginToggling: () => false,
                    isMcpEnabled: () => false,
                    isMcpToggling: () => false,
                    isSkillEnabled: () => false,
                    isSkillSavedEnabled: () => false,
                    isSkillToggling: () => false,
                    isPluginSkillsBusy: () => false,
                    refreshingAll: () => false,
                    refreshingServers: () => ({}),
                    pluginDetails: () => ({}),
                    pluginDetailLoading: () => ({}),
                    pluginDetailErrors: () => ({}),
                    mcpDetails: () => ({}),
                    mcpDetailVersions: () => ({}),
                    mcpDetailLoading: () => ({}),
                    mcpDetailErrors: () => ({}),
                    skillDetails: () => ({}),
                    skillDetailLoading: () => ({}),
                    skillDetailErrors: () => ({}),
                    getLogoDataUrl: () => undefined,
                    fetchPluginDetail: async () => null,
                    fetchMcpServerDetail: async () => null,
                    fetchSkillDetail: async () => null,
                    setPluginEnabled: async () => false,
                    installPlugin: async () => ({ ok: false, findings: [] }),
                    uninstallPlugin: async () => false,
                    savePluginVariables: async () => false,
                    saveMcpVariables: async () => false,
                    validatePlugin: async () => ({ ok: false, findings: [] }),
                    refreshPlugins: async () => {},
                    refreshSkills: async () => {},
                    setWorkspaceTrust: async () => false,
                    setMcpEnabled: async () => false,
                    upsertMcpServer: async () => false,
                    removeMcpServer: async () => false,
                    updateMcpToolPolicy: async () => false,
                    refreshMcpServer: async () => {},
                    validateSkill: async () => ({ ok: false, stem: "", errors: [], warnings: [] }),
                    upsertSkill: async () => ({ ok: false }),
                    deleteSkill: async () => false,
                    setSkillEnabled: async () => false,
                    setPluginSkillsEnabledAll: async () => false,
                    oauthPending: () => null,
                    startMcpOAuth: async () => false,
                    cancelMcpOAuth: () => {},
                    signOutMcpOAuth: async () => false,
                    showInstallPluginModal: () => false,
                    openInstallPluginModal: () => {},
                    closeInstallPluginModal: () => {},
                    mcpModal: () => null,
                    editingMcpServer: () => null,
                    openAddMcpModal: () => {},
                    openEditMcpModal: () => {},
                    closeEditMcpModal: () => {},
                    editingSkill: () => null,
                    openEditSkillModal: () => {},
                    closeEditSkillModal: () => {},
                    showPluginFolderModal: () => false,
                    pluginFolderCurrent: () => "",
                    pluginFolderParent: () => "",
                    pluginFolderEntries: () => [],
                    pluginFolderLoading: () => false,
                    pluginFolderError: () => "",
                    browsePluginFolders: () => {},
                    openPluginFolderBrowser: () => {},
                    closePluginFolderBrowser: () => {},
                    confirmPluginFolderPick: () => {},
                    errorCount: () => 0,
                    warningCount: () => 0,
                    initializingCount: () => 0,
                    activeCount: () => 0,
                    attentionTone: () => "none",
                    attentionLabel: () => "",
                    handleMessage: () => false,
                    onDisconnected: () => {},
                    reset: () => {},
                  };
                }

                export function renderSecretsTabSsr(opts) {
                  const p = makePluginsCtx(opts);
                  return renderToString(() => (
                    <PluginsCtx.Provider value={p}>
                      <SecretsTab
                        hostOnline={() => opts.hostOnline ?? true}
                        active={() => true}
                        initialMode={opts.initialMode}
                        initialPanel={opts.initialPanel}
                      />
                    </PluginsCtx.Provider>
                  ));
                }

                export function renderPluginsViewSsr(opts) {
                  const p = makePluginsCtx(opts);
                  const online = opts.hostOnline ?? true;
                  const empty = {};
                  return renderToString(() => (
                    <RemoteCodeProvider
                      host={{ activeHost: () => ({ id: "h1", name: "dev", status: online ? "online" : "offline" }), wsOpen: () => online }}
                      session={{ projects: () => [], currentProject: () => null, activeProject: () => null }}
                      ui={{ pluginsRoute: () => ({ tab: opts.tab ?? "secrets" }), setPluginsRoute: () => {}, setPluginsView: () => {}, isMobile: () => false }}
                      plugins={p}
                      transcript={empty}
                      turnChanges={empty}
                      composer={{ inputPrompt: () => "", setInputPrompt: () => {} }}
                      modal={empty}
                      queue={empty}
                      background={{ sessionJobs: () => [] }}
                    >
                      <PluginsView />
                    </RemoteCodeProvider>
                  ));
                }

                export function renderSecretApprovalSsr(approval) {
                  return renderToString(() => (
                    <BackgroundCtx.Provider value={{ sessionJobs: () => [] }}>
                      <ApprovalCard
                        pendingApproval={() => approval}
                        convWidthClass={() => "max-w-3xl"}
                        respondApproval={() => {}}
                        accessMode={() => "auto"}
                      />
                    </BackgroundCtx.Provider>
                  ));
                }
              `;
              const transformed = await transformAsync(entryCode, {
                filename: virtualEntryPath,
                presets: [[solidPreset, { generate: "ssr", hydratable: false }]],
                babelrc: false,
                configFile: false,
              });
              return { contents: transformed?.code ?? entryCode, loader: "js" };
            });

            build.onResolve({ filter: /^virtual:icons$/ }, () => ({
              path: "virtual:icons",
              namespace: "virtual-icons",
            }));
            build.onLoad({ filter: /.*/, namespace: "virtual-icons" }, () => ({
              contents: `
                export const registry = new Proxy({}, {
                  get(_target, prop) {
                    if (typeof prop !== "string") return undefined;
                    return { width: 24, height: 24, body: '<g data-glyph="' + prop + '"></g>' };
                  }
                });
                export const icons = registry;
                export default registry;
              `,
              loader: "js",
            }));

            build.onLoad({ filter: /\.css$/ }, () => ({
              contents: "",
              loader: "js",
            }));

            build.onLoad({ filter: /\.(js|ts)x$/ }, async (args) => {
              if (args.path.endsWith("__ssr_secrets_ui_entry__.tsx")) return undefined;
              const code = await readFile(args.path, "utf8");
              const out = await transformAsync(code, {
                filename: args.path,
                presets: [
                  [solidPreset, { generate: "ssr", hydratable: false }],
                  [tsPreset, { isTSX: true, allExtensions: true }],
                ],
                sourceMaps: false,
                babelrc: false,
                configFile: false,
              });
              return { contents: out?.code ?? code, loader: "js" };
            });
          },
        },
      ],
    });

    if (!buildRes.success || buildRes.outputs.length === 0) {
      throw new Error(`Failed to bundle SSR secrets harness: ${JSON.stringify(buildRes.logs)}`);
    }
    const jsText = await buildRes.outputs[0]!.text();
    const mod = await import(
      `data:text/javascript;base64,${Buffer.from(jsText, "utf8").toString("base64")}`
    );
    renderSecretsTabSsr = mod.renderSecretsTabSsr;
    renderPluginsViewSsr = mod.renderPluginsViewSsr;
    renderSecretApprovalSsr = mod.renderSecretApprovalSsr;
  });

  test("renders Unconfigured encrypted vault setup state", () => {
    const html = renderSecretsTabSsr({ configured: false, locked: false });
    expect(html).toContain('data-secrets-state="unconfigured"');
    expect(html).toContain("Create encrypted secrets vault");
    expect(html).toContain("AES-256-GCM");
    expect(html).toContain('data-secret-field="setup-password"');
    expect(html).toContain('data-secret-field="setup-confirm"');
    expect(html).toContain("Create encrypted vault");
    expect(html).toContain('data-glyph="lucide:shield-check"');
  });

  test("renders Locked vault state with unlock form and destructive Reset vault confirm button", () => {
    const html = renderSecretsTabSsr({ configured: true, locked: true });
    expect(html).toContain('data-secrets-state="locked"');
    expect(html).toContain("Secrets vault is locked");
    expect(html).toContain('data-secret-field="unlock-password"');
    expect(html).toContain("Unlock vault");
    expect(html).toContain("Reset vault");
    expect(html).toContain('data-glyph="lucide:lock"');
  });

  test("renders Unlocked List mode with masked dots, per-row eye toggle, copy placeholder, ask toggle, and zero plaintext leak", () => {
    const html = renderSecretsTabSsr({
      configured: true,
      locked: false,
      secrets: [
        { name: "OPENAI_API_KEY", value: "sk-live-never-render-plaintext", ask: false },
        { name: "STRIPE_SECRET", value: "rk-live-must-stay-masked", ask: true },
      ],
    });

    expect(html).toContain('data-secrets-state="unlocked"');
    expect(html).toContain("$[SECRET:KEY_NAME]$");
    expect(html).toContain("List");
    expect(html).toContain("Raw text");
    expect(html).toContain("data-secret-lock");
    expect(html).toContain("data-secret-change-password");
    expect(html).toContain('data-secret-row="OPENAI_API_KEY"');
    expect(html).toContain('data-secret-row="STRIPE_SECRET"');
    expect(html).toContain("••••••••••••");
    expect(html).toContain('data-secret-reveal="OPENAI_API_KEY"');
    expect(html).toContain('data-secret-copy="OPENAI_API_KEY"');
    expect(html).toContain('data-rc-tip="Copy $[SECRET:OPENAI_API_KEY]$"');
    expect(html).toContain('data-secret-ask-toggle="STRIPE_SECRET"');
    expect(html).toContain("data-secret-ask-badge");
    expect(html).toContain('data-glyph="lucide:shield-alert"');
    expect(html).toContain('data-glyph="lucide:eye"');
    expect(html).toContain('data-glyph="lucide:pencil"');
    expect(html).toContain('data-glyph="lucide:trash-2"');
    // Plaintext values MUST NOT appear in masked List mode HTML
    expect(html).not.toContain("sk-live-never-render-plaintext");
    expect(html).not.toContain("rk-live-must-stay-masked");
  });

  test("renders Unlocked empty state, inline Add form, Change password panel, and Raw text mode legend", () => {
    const emptyHtml = renderSecretsTabSsr({ configured: true, locked: false, secrets: [] });
    expect(emptyHtml).toContain("No secrets yet");
    expect(emptyHtml).toContain("Add secret");
    expect(emptyHtml).toContain("Edit as raw text");

    const addFormHtml = renderSecretsTabSsr({
      configured: true,
      locked: false,
      secrets: [],
      initialPanel: "add",
    });
    expect(addFormHtml).toContain("data-secret-form");
    expect(addFormHtml).toContain('placeholder="MY_API_KEY"');
    expect(addFormHtml).toContain("Ask before use");
    expect(addFormHtml).toContain("Prompt for approval when a tool uses this secret");

    const changePwHtml = renderSecretsTabSsr({
      configured: true,
      locked: false,
      secrets: [{ name: "K", value: "V", ask: false }],
      initialPanel: "change-password",
    });
    expect(changePwHtml).toContain("data-secret-change-password-form");
    expect(changePwHtml).toContain("Change vault password");
    expect(changePwHtml).toContain('data-secret-field="current-password"');
    expect(changePwHtml).toContain('data-secret-field="new-password"');
    expect(changePwHtml).toContain('data-secret-field="confirm-new-password"');
    expect(changePwHtml).toContain("Update password");

    const rawHtml = renderSecretsTabSsr({
      configured: true,
      locked: false,
      initialMode: "raw",
      secrets: [
        { name: "AUTO_KEY", value: "abc=123", ask: false },
        { name: "ASK_KEY", value: "https://a:b@host", ask: true },
      ],
    });
    expect(rawHtml).toContain("data-secrets-raw-editor");
    expect(rawHtml).toContain("NAME=VALUE");
    expect(rawHtml).toContain("NAME:VALUE");
    expect(rawHtml).toContain("# comment");
    expect(rawHtml).toContain("SCREAMING_SNAKE_CASE");
    expect(rawHtml).toContain("data-secrets-raw-blur-toggle");
    expect(rawHtml).toContain("AUTO_KEY=abc=123");
    expect(rawHtml).toContain("ASK_KEY:https://a:b@host");
    expect(rawHtml).toContain("Save changes");
    expect(rawHtml).toContain("Discard");
  });

  test("PluginsView renders Addons sections, 4th Secrets tab with lock icon when locked and numeric count when unlocked", () => {
    const lockedHtml = renderPluginsViewSsr({ configured: true, locked: true, tab: "secrets" });
    expect(lockedHtml).toContain('aria-label="Addons sections"');
    expect(lockedHtml).toContain(">Plugins<");
    expect(lockedHtml).toContain(">MCP<");
    expect(lockedHtml).toContain(">Skills<");
    expect(lockedHtml).toContain(">Secrets<");
    expect(lockedHtml).toContain('data-glyph="lucide:lock"');
    expect(lockedHtml).toContain('aria-label="Add secret"');

    const unlockedHtml = renderPluginsViewSsr({
      configured: true,
      locked: false,
      secretsCount: 3,
      secrets: [
        { name: "A", value: "1", ask: false },
        { name: "B", value: "2", ask: false },
        { name: "C", value: "3", ask: true },
      ],
      tab: "secrets",
    });
    expect(unlockedHtml).toContain(">Secrets<");
    expect(unlockedHtml).toContain(">3<");
    expect(unlockedHtml).toContain('data-rc-tip="Refresh secrets"');
  });

  test("ApprovalCard polishes capability === 'secret' with lucide:key-round, Secret access pill, and $[SECRET:NAME]$ target badge", () => {
    expect(normalizePermissionCapability("secret")).toBe("secret");
    const norm = normalizePendingApproval({
      callId: "call-sec-1",
      tool: "bash",
      args: { command: "curl -H 'Authorization: Bearer $[SECRET:STRIPE_KEY]$' https://api.stripe.com/v1/charges" },
      capability: "secret",
      target: "$[SECRET:STRIPE_KEY]$",
      reason: "Tool call uses ask-protected secret $[SECRET:STRIPE_KEY]$",
      accessMode: "auto",
      canAllowSession: false,
      canAllowAlways: false,
    });
    expect(norm?.capability).toBe("secret");

    const html = renderSecretApprovalSsr(norm!);
    expect(html).toContain('data-glyph="lucide:key-round"');
    expect(html).toContain(">Use secret<");
    expect(html).toContain('data-approval-capability="secret"');
    expect(html).toContain(">Secret access<");
    expect(html).toContain("data-approval-target");
    expect(html).toContain("$[SECRET:STRIPE_KEY]$");
    // Whisper-quiet Arc invariants
    expect(html).not.toContain("bg-warning-subtle");
    expect(html).not.toContain("border-warning");
    expect(html).not.toContain("font-semibold");
    expect(html).not.toContain("font-bold");
  });
});

describe("Addons → Secrets wiring & Lucide icon hygiene", () => {
  test("WorkspaceSidebar, IndirectCodePage, and PluginsView wire Addons → Secrets cleanly", () => {
    const sidebar = readWeb("web/src/indirect-code/components/WorkspaceSidebar.tsx");
    const page = readWeb("web/src/indirect-code/IndirectCodePage.tsx");
    const pluginsView = readWeb("web/src/indirect-code/components/plugins/PluginsView.tsx");
    const secretsTab = readWeb("web/src/indirect-code/components/plugins/SecretsTab.tsx");

    expect(sidebar).toContain('data-nav="plugins"');
    expect(sidebar).toContain(">Addons<");

    expect(page).toContain('pluginsTab() === "secrets"');
    expect(page).toContain('"Secrets"');
    expect(page).toContain('"lucide:key-round"');
    expect(page).toContain('tabParam === "secrets"');
    expect(page).toContain("secretsConfigured: () => mirror.configDoc()?.secretsConfigured");
    expect(page).toContain("secretsLocked: () => mirror.configDoc()?.secretsLocked");
    expect(page).toContain("secretsCount: () => mirror.configDoc()?.secretsCount ?? 0");

    expect(pluginsView).toContain('label="Addons sections"');
    expect(pluginsView).toContain('value: "secrets"');
    expect(pluginsView).toContain("<SecretsTab");

    // Verify every lucide:* icon used in SecretsTab.tsx and PluginsView.tsx resolves non-hidden
    const lucideRaw = JSON.parse(
      readFileSync(join(ROOT, "node_modules/@iconify-json/lucide/icons.json"), "utf8"),
    ) as {
      icons: Record<string, { body: string; hidden?: boolean }>;
      aliases?: Record<string, { parent: string }>;
    };
    const resolveIcon = (iconName: string, visited = new Set<string>()): boolean => {
      if (visited.has(iconName)) return false;
      visited.add(iconName);
      const direct = lucideRaw.icons[iconName];
      if (direct) return !direct.hidden;
      const alias = lucideRaw.aliases?.[iconName];
      return alias?.parent ? resolveIcon(alias.parent, visited) : false;
    };

    const bad: string[] = [];
    for (const [label, src] of [
      ["SecretsTab.tsx", secretsTab],
      ["PluginsView.tsx", pluginsView],
    ] as const) {
      for (const m of src.matchAll(/lucide:([a-z0-9-]+)/g)) {
        if (!resolveIcon(m[1]!)) bad.push(`${label}:lucide:${m[1]}`);
      }
    }
    expect(bad).toEqual([]);
  });

  test("shortSecretValueWarning warns (non-blocking) for <=2 chars or <=3 ASCII chars only", async () => {
    const { shortSecretValueWarning } = await import("../web/src/indirect-code/utils/secrets");
    expect(shortSecretValueWarning("")).toBeNull();
    expect(shortSecretValueWarning("a")).toContain("Very short value");
    expect(shortSecretValueWarning("ab")).toContain("Very short value");
    expect(shortSecretValueWarning("abc")).toContain("Very short value");
    expect(shortSecretValueWarning("éç")).toContain("Very short value"); // 2 non-ASCII chars still <=2
    expect(shortSecretValueWarning("éçã")).toBeNull(); // 3 non-ASCII chars -> no warning
    expect(shortSecretValueWarning("abcd")).toBeNull(); // 4 ASCII chars -> no warning
    expect(shortSecretValueWarning("sk-live-12345")).toBeNull();
  });
});
