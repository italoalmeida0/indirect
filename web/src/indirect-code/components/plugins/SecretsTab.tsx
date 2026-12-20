import { createEffect, createMemo, createSignal, For, on, onCleanup, Show, untrack } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Alert, EmptyState, Spinner, Switch } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { SegmentedControl } from "../../../ds/components/segmented";
import { press } from "../../../ds/motion/press";
import { copyToClipboard } from "../../../ui";
import { usePluginsCtx } from "../../ctx";
import type { SecretEntry } from "../../daemon-protocol";
import {
  formatRawSecretsText,
  formatSecretPlaceholder,
  normalizeSecretName,
  parseRawSecretsText,
  shortSecretValueWarning,
} from "../../utils/secrets";
import {
  InventoryIconTile,
  InventorySearch,
  RowConfirmDelete,
} from "./Inventory";
import { SecretVaultForgotControls } from "../SecretVaultUnlockModal";

export type SecretsViewMode = "list" | "raw";

const MIN_VAULT_PASSWORD_LEN = 6;
const EXAMPLE_PLACEHOLDER = formatSecretPlaceholder("KEY_NAME");

const SECRETS_MODE_OPTIONS: Array<{ value: SecretsViewMode; label: string }> = [
  { value: "list", label: "List" },
  { value: "raw", label: "Raw text" },
];

function PasswordField(props: {
  id: string;
  label: string;
  value: string;
  onInput: (val: string) => void;
  placeholder: string;
  autocomplete: string;
  disabled?: boolean;
  dataAttr?: string;
  inputRef?: (el: HTMLInputElement) => void;
}) {
  const [visible, setVisible] = createSignal(false);
  return (
    <div class="space-y-1">
      <label for={props.id} class="block text-xs font-medium text-fg-secondary">
        {props.label}
      </label>
      <div class="relative min-w-0">
        <input
          id={props.id}
          ref={props.inputRef}
          type={visible() ? "text" : "password"}
          autocomplete={props.autocomplete}
          spellcheck={false}
          disabled={props.disabled}
          value={props.value}
          onInput={(e) => props.onInput(e.currentTarget.value)}
          placeholder={props.placeholder}
          data-secret-field={props.dataAttr}
          class="h-8 w-full rounded-lg border border-border-strong bg-surface pl-2.5 pr-8 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none disabled:opacity-50"
        />
        <button
          type="button"
          ref={press}
          onClick={() => setVisible((v) => !v)}
          class="absolute right-1 top-1/2 -translate-y-1/2 inline-flex h-6 w-6 items-center justify-center rounded-md text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
          aria-label={visible() ? `Hide ${props.label.toLowerCase()}` : `Show ${props.label.toLowerCase()}`}
          data-rc-tip={visible() ? "Hide password" : "Show password"}
        >
          <Iconify icon={visible() ? "iconoven:eye-off" : "iconoven:eye"} size={13} />
        </button>
      </div>
    </div>
  );
}

export interface SecretsTabProps {
  hostOnline: () => boolean;
  active?: () => boolean;
  initialMode?: SecretsViewMode;
  initialPanel?: "add" | "change-password";
}

export function SecretsTab(props: SecretsTabProps) {
  const p = usePluginsCtx();

  const [viewMode, setViewMode] = createSignal<SecretsViewMode>(
    untrack(() => props.initialMode ?? "list"),
  );
  const [query, setQuery] = createSignal("");
  const [revealed, setRevealed] = createSignal<Record<string, boolean>>({});
  const [copiedKey, setCopiedKey] = createSignal<string | null>(null);
  const [exampleCopied, setExampleCopied] = createSignal(false);

  // Inline Add / Edit secret form state
  const [formOpen, setFormOpen] = createSignal(untrack(() => props.initialPanel === "add"));
  const [editingOriginalName, setEditingOriginalName] = createSignal<string | null>(null);
  const [draftName, setDraftName] = createSignal("");
  const [draftValue, setDraftValue] = createSignal("");
  const [draftAsk, setDraftAsk] = createSignal(false);
  const [draftValueVisible, setDraftValueVisible] = createSignal(false);
  let nameInputEl: HTMLInputElement | undefined;

  // Raw text editor state
  const [rawText, setRawText] = createSignal(untrack(() => formatRawSecretsText(p.secrets())));
  const [rawDirty, setRawDirty] = createSignal(false);
  const [rawBlurred, setRawBlurred] = createSignal(false);
  const [pendingSwitchToList, setPendingSwitchToList] = createSignal(false);

  // Setup vault state (unconfigured)
  const [setupPassword, setSetupPassword] = createSignal("");
  const [setupConfirm, setSetupConfirm] = createSignal("");
  const [setupError, setSetupError] = createSignal("");

  // Unlock vault state (locked)
  const [unlockPassword, setUnlockPassword] = createSignal("");
  const [unlockError, setUnlockError] = createSignal("");

  // Change password inline panel state (unlocked)
  const [changePwOpen, setChangePwOpen] = createSignal(
    untrack(() => props.initialPanel === "change-password"),
  );
  const [currentPassword, setCurrentPassword] = createSignal("");
  const [newPassword, setNewPassword] = createSignal("");
  const [confirmNewPassword, setConfirmNewPassword] = createSignal("");
  const [changePwError, setChangePwError] = createSignal("");

  let copyResetTimer: ReturnType<typeof setTimeout> | undefined;
  let exampleCopyTimer: ReturnType<typeof setTimeout> | undefined;

  onCleanup(() => {
    if (copyResetTimer !== undefined) clearTimeout(copyResetTimer);
    if (exampleCopyTimer !== undefined) clearTimeout(exampleCopyTimer);
  });

  const isActive = createMemo(() => props.active?.() ?? true);
  const isConfigured = createMemo(() => p.secretsConfigured());
  const isLocked = createMemo(() => isConfigured() && p.secretsLocked());
  const isUnlocked = createMemo(() => isConfigured() && !isLocked());

  // Fetch secrets whenever the Secrets tab becomes active and host is online.
  createEffect(() => {
    if (!isActive() || !props.hostOnline()) return;
    if (!p.secretsLoaded() && !p.secretsLoading()) {
      void p.fetchSecrets({ silent: true });
    }
  });

  // Also refresh on tab activation when host is online so external changes stay current.
  createEffect(
    on(
      isActive,
      (activeNow) => {
        if (activeNow && props.hostOnline() && !p.secretsLoading()) {
          void p.fetchSecrets({ silent: true });
        }
      },
      { defer: true },
    ),
  );

  // Wipe ephemeral revealed values & transient forms whenever the vault locks or resets.
  createEffect(
    on(
      isUnlocked,
      (unlocked) => {
        if (!unlocked) {
          setRevealed({});
          setFormOpen(false);
          setEditingOriginalName(null);
          setDraftName("");
          setDraftValue("");
          setDraftAsk(false);
          setDraftValueVisible(false);
          setChangePwOpen(false);
          setCurrentPassword("");
          setNewPassword("");
          setConfirmNewPassword("");
          setChangePwError("");
          setRawText("");
          setRawDirty(false);
          setPendingSwitchToList(false);
        }
      },
      { defer: true },
    ),
  );

  // Keep rawText synced with saved secrets whenever raw editor is clean.
  createEffect(() => {
    const entries = p.secrets();
    if (!rawDirty()) {
      setRawText(formatRawSecretsText(entries));
    }
  });

  // Respond to topbar "Add secret" button.
  createEffect(
    on(
      () => p.secretAddTrigger(),
      () => {
        if (!isUnlocked()) return;
        if (viewMode() === "raw") {
          if (rawDirty()) {
            setPendingSwitchToList(true);
            return;
          }
          setViewMode("list");
        }
        openAddForm();
      },
      { defer: true },
    ),
  );

  const focusNameInput = () => {
    if (typeof requestAnimationFrame === "function") {
      requestAnimationFrame(() => nameInputEl?.focus({ preventScroll: true }));
    } else {
      nameInputEl?.focus?.();
    }
  };

  function openAddForm() {
    setChangePwOpen(false);
    setEditingOriginalName(null);
    setDraftName("");
    setDraftValue("");
    setDraftAsk(false);
    setDraftValueVisible(false);
    setFormOpen(true);
    focusNameInput();
  }

  function openEditForm(entry: SecretEntry) {
    setChangePwOpen(false);
    setEditingOriginalName(entry.name);
    setDraftName(entry.name);
    setDraftValue(entry.value);
    setDraftAsk(entry.ask);
    setDraftValueVisible(false);
    setFormOpen(true);
    focusNameInput();
  }

  function closeInlineForm() {
    setFormOpen(false);
    setEditingOriginalName(null);
    setDraftName("");
    setDraftValue("");
    setDraftAsk(false);
    setDraftValueVisible(false);
  }

  function openChangePasswordPanel() {
    closeInlineForm();
    setCurrentPassword("");
    setNewPassword("");
    setConfirmNewPassword("");
    setChangePwError("");
    setChangePwOpen(true);
  }

  function closeChangePasswordPanel() {
    setChangePwOpen(false);
    setCurrentPassword("");
    setNewPassword("");
    setConfirmNewPassword("");
    setChangePwError("");
  }

  // --- Pure reactive validations (all dependencies declared above!) ---

  const filteredSecrets = createMemo(() => {
    const q = query().trim().toLowerCase();
    const list = p.secrets();
    if (!q) return list;
    return list.filter((entry) => entry.name.toLowerCase().includes(q));
  });

  const filteredSecretNames = createMemo(
    () => filteredSecrets().map((entry) => entry.name),
    undefined,
    {
      equals: (a, b) => a.length === b.length && a.every((name, idx) => name === b[idx]),
    },
  );
  const secretByName = createMemo(() => {
    const map = new Map<string, SecretEntry>();
    for (const entry of filteredSecrets()) map.set(entry.name, entry);
    return map;
  });

  const normalizedDraftName = createMemo(() => {
    const raw = draftName();
    if (!raw.trim()) return null;
    return normalizeSecretName(raw);
  });

  const draftDuplicateError = createMemo(() => {
    const res = normalizedDraftName();
    if (!res || !res.ok) return "";
    const orig = editingOriginalName();
    if (orig && res.name === orig) return "";
    if (p.secrets().some((s) => s.name === res.name)) {
      return `Secret "${res.name}" already exists.`;
    }
    return "";
  });

  const draftNameError = createMemo(() => {
    const res = normalizedDraftName();
    if (res && !res.ok) return res.error;
    return draftDuplicateError();
  });

  const draftNamePreview = createMemo(() => {
    const res = normalizedDraftName();
    if (!res || !res.ok || draftDuplicateError()) return "";
    return res.name !== draftName().trim() ? res.name : "";
  });

  const draftValueError = createMemo(() =>
    /[\r\n]/.test(draftValue()) ? "Secret values must be a single line." : "",
  );

  const canSaveInlineForm = createMemo(() => {
    const res = normalizedDraftName();
    return Boolean(
      props.hostOnline() &&
        !p.secretsSaving() &&
        res &&
        res.ok &&
        !draftDuplicateError() &&
        draftValue().length > 0 &&
        !draftValueError(),
    );
  });

  const parsedRaw = createMemo(() => parseRawSecretsText(rawText()));
  const rawErrors = createMemo(() => {
    const res = parsedRaw();
    return res.ok ? [] : res.errors;
  });
  const rawEntryCount = createMemo(() => {
    const res = parsedRaw();
    return res.ok ? res.entries.length : 0;
  });
  const draftShortWarning = createMemo(() => shortSecretValueWarning(draftValue()));
  const rawShortWarnings = createMemo(() => {
    const res = parsedRaw();
    if (!res.ok) return [] as Array<{ name: string; warning: string }>;
    const out: Array<{ name: string; warning: string }> = [];
    for (const entry of res.entries) {
      const w = shortSecretValueWarning(entry.value);
      if (w) out.push({ name: entry.name, warning: w });
    }
    return out;
  });

  const setupValidationError = createMemo(() => {
    const pw = setupPassword();
    const cf = setupConfirm();
    if (pw.length > 0 && pw.length < MIN_VAULT_PASSWORD_LEN) {
      return `Password must be at least ${MIN_VAULT_PASSWORD_LEN} characters.`;
    }
    if (cf.length > 0 && pw !== cf) {
      return "Passwords do not match.";
    }
    return "";
  });

  const canCreateVault = createMemo(
    () =>
      props.hostOnline() &&
      !p.secretsSaving() &&
      setupPassword().length >= MIN_VAULT_PASSWORD_LEN &&
      setupPassword() === setupConfirm(),
  );

  const changePwValidationError = createMemo(() => {
    const next = newPassword();
    const cf = confirmNewPassword();
    if (next.length > 0 && next.length < MIN_VAULT_PASSWORD_LEN) {
      return `New password must be at least ${MIN_VAULT_PASSWORD_LEN} characters.`;
    }
    if (cf.length > 0 && next !== cf) {
      return "New passwords do not match.";
    }
    return "";
  });

  const canChangePassword = createMemo(
    () =>
      props.hostOnline() &&
      !p.secretsSaving() &&
      currentPassword().length > 0 &&
      newPassword().length >= MIN_VAULT_PASSWORD_LEN &&
      newPassword() === confirmNewPassword(),
  );

  // --- Handlers ---

  function enterRawMode() {
    closeInlineForm();
    setPendingSwitchToList(false);
    setRawText(formatRawSecretsText(p.secrets()));
    setRawDirty(false);
    setViewMode("raw");
  }

  function handleModeChange(next: SecretsViewMode) {
    if (next === viewMode()) return;
    if (next === "raw") {
      enterRawMode();
      return;
    }
    if (rawDirty()) {
      setPendingSwitchToList(true);
      return;
    }
    setPendingSwitchToList(false);
    setViewMode("list");
  }

  function discardRaw(switchToList = false) {
    setRawText(formatRawSecretsText(p.secrets()));
    setRawDirty(false);
    setPendingSwitchToList(false);
    if (switchToList) setViewMode("list");
  }

  async function saveRaw(switchToList = false) {
    const parsed = parsedRaw();
    if (!parsed.ok || !rawDirty() || !props.hostOnline() || p.secretsSaving()) return;
    const res = await p.saveSecrets(parsed.entries, "Secrets saved");
    if (res.ok) {
      setRawText(formatRawSecretsText(res.secrets ?? parsed.entries));
      setRawDirty(false);
      setPendingSwitchToList(false);
      if (switchToList) setViewMode("list");
    }
  }

  async function handleInlineFormSubmit(e: Event) {
    e.preventDefault();
    if (!canSaveInlineForm()) return;
    const norm = normalizedDraftName();
    if (!norm || !norm.ok) return;
    const entry: SecretEntry = {
      name: norm.name,
      value: draftValue(),
      ask: draftAsk(),
    };
    const orig = editingOriginalName();
    const list = p.secrets();
    const next = orig
      ? list.map((item) => (item.name === orig ? entry : item))
      : [...list, entry];
    const res = await p.saveSecrets(
      next,
      orig ? `Updated ${entry.name}` : `Added ${entry.name}`,
    );
    if (res.ok) {
      closeInlineForm();
    }
  }

  async function handleToggleAsk(entry: SecretEntry, nextAsk: boolean) {
    if (!props.hostOnline() || p.secretsSaving()) return;
    const next = p.secrets().map((item) =>
      item.name === entry.name ? { ...item, ask: nextAsk } : item,
    );
    await p.saveSecrets(
      next,
      nextAsk ? `Ask before use enabled for ${entry.name}` : `Ask before use disabled for ${entry.name}`,
    );
  }

  async function handleDeleteSecret(name: string) {
    if (!props.hostOnline() || p.secretsSaving()) return;
    const next = p.secrets().filter((item) => item.name !== name);
    const res = await p.saveSecrets(next, `Deleted ${name}`);
    if (res.ok) {
      if (editingOriginalName() === name) closeInlineForm();
      setRevealed((prev) => {
        if (!(name in prev)) return prev;
        const copy = { ...prev };
        delete copy[name];
        return copy;
      });
    }
  }

  function toggleReveal(name: string) {
    setRevealed((prev) => ({ ...prev, [name]: !prev[name] }));
  }

  async function copyPlaceholder(name: string) {
    const placeholder = formatSecretPlaceholder(name);
    const ok = await copyToClipboard(placeholder);
    if (ok) {
      p.toast(`Copied ${placeholder}`, "ok");
      setCopiedKey(name);
      if (copyResetTimer !== undefined) clearTimeout(copyResetTimer);
      copyResetTimer = setTimeout(() => setCopiedKey(null), 1500);
    } else {
      p.toast("Could not copy automatically. Copy the placeholder manually.", "err");
    }
  }

  async function copyExamplePlaceholder() {
    const ok = await copyToClipboard(EXAMPLE_PLACEHOLDER);
    if (ok) {
      p.toast(`Copied ${EXAMPLE_PLACEHOLDER}`, "ok");
      setExampleCopied(true);
      if (exampleCopyTimer !== undefined) clearTimeout(exampleCopyTimer);
      exampleCopyTimer = setTimeout(() => setExampleCopied(false), 1500);
    } else {
      p.toast("Could not copy automatically.", "err");
    }
  }

  async function handleSetupSubmit(e: Event) {
    e.preventDefault();
    if (!canCreateVault()) return;
    setSetupError("");
    const res = await p.setupSecretsVault(setupPassword());
    if (res.ok) {
      setSetupPassword("");
      setSetupConfirm("");
      setSetupError("");
    } else {
      setSetupError(res.error || "Could not create secrets vault.");
    }
  }

  async function handleUnlockSubmit(e: Event) {
    e.preventDefault();
    if (!props.hostOnline() || p.secretsSaving() || !unlockPassword()) return;
    setUnlockError("");
    const res = await p.unlockSecretsVault(unlockPassword());
    if (res.ok) {
      setUnlockPassword("");
      setUnlockError("");
    } else {
      setUnlockError(res.error || "Incorrect vault password");
    }
  }

  async function handleResetVault() {
    if (!props.hostOnline() || p.secretsSaving()) return;
    const res = await p.resetSecretsVault();
    if (res.ok) {
      setUnlockPassword("");
      setUnlockError("");
    }
  }

  async function handleChangePasswordSubmit(e: Event) {
    e.preventDefault();
    if (!canChangePassword()) return;
    setChangePwError("");
    const res = await p.changeSecretsPassword(currentPassword(), newPassword());
    if (res.ok) {
      closeChangePasswordPanel();
    } else {
      setChangePwError(res.error || "Could not update vault password.");
    }
  }

  const vaultControls = () => (
    <>
      <SegmentedControl
        size="sm"
        label="Secrets view mode"
        value={viewMode()}
        onChange={handleModeChange}
        options={SECRETS_MODE_OPTIONS}
      />
      <button
        type="button"
        ref={press}
        data-secret-change-password
        data-active={changePwOpen() ? "true" : undefined}
        disabled={!props.hostOnline() || p.secretsSaving()}
        onClick={() => (changePwOpen() ? closeChangePasswordPanel() : openChangePasswordPanel())}
        class={`rc-vault-btn inline-flex h-8 w-8 sm:w-auto shrink-0 items-center justify-center gap-1.5 rounded-lg border sm:px-2.5 text-xs font-medium transition-colors cursor-pointer disabled:opacity-45 ${
          changePwOpen()
            ? "border-accent/40 bg-accent-subtle text-accent"
            : "border-border bg-surface text-fg-secondary hover:bg-surface-muted hover:text-fg"
        }`}
        aria-expanded={changePwOpen()}
        aria-label="Change vault password"
        data-rc-tip="Change vault password"
      >
        <Iconify icon="iconoven:key" size={13} class="shrink-0" />
        <span class="hidden sm:inline">Password</span>
      </button>
      <button
        type="button"
        ref={press}
        data-secret-lock
        disabled={!props.hostOnline() || p.secretsSaving()}
        onClick={() => void p.lockSecretsVault()}
        class="rc-vault-btn inline-flex h-8 shrink-0 items-center gap-1.5 rounded-lg border border-border bg-surface px-2.5 text-xs font-medium text-fg-secondary hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer disabled:opacity-45"
        aria-label="Lock vault"
        data-rc-tip="Lock secrets vault"
      >
        <Iconify icon="iconoven:lock" size={13} class="shrink-0" />
        <span>Lock</span>
      </button>
    </>
  );

  return (
    <div class="space-y-4">
      {/* Initial loading state before first vault status arrives */}
      <Show
        when={!p.secretsLoading() || p.secretsLoaded() || isConfigured()}
        fallback={
          <div class="rc-inventory-card px-4 py-12 flex items-center justify-center gap-2 text-xs text-fg-muted">
            <Spinner class="w-4 h-4 text-accent" />
            <span>Loading secrets…</span>
          </div>
        }
      >
        {/* State 1: Unconfigured — Create encrypted vault */}
        <Show when={!isConfigured()}>
          <div data-secrets-state="unconfigured" class="mx-auto max-w-md py-6 sm:py-10">
            <form
              onSubmit={(e) => void handleSetupSubmit(e)}
              class="rc-inventory-card rc-inventory-form overflow-hidden"
            >
              <div class="px-5 pt-6 pb-4 text-center space-y-2.5 border-b border-border-subtle">
                <div class="flex justify-center">
                  <InventoryIconTile icon="iconoven:shield-check" tone="accent" />
                </div>
                <div class="space-y-1">
                  <h2 class="text-sm font-medium text-fg">Create encrypted secrets vault</h2>
                  <p class="text-xs text-fg-secondary leading-relaxed">
                    Secrets are encrypted at rest on your host with AES-256-GCM. Choose a password to protect your vault.
                  </p>
                </div>
              </div>

              <div class="px-5 py-4 space-y-3">
                <PasswordField
                  id="rc-secret-setup-password"
                  label="Vault password"
                  value={setupPassword()}
                  onInput={(v) => {
                    setSetupPassword(v);
                    if (setupError()) setSetupError("");
                  }}
                  placeholder={`At least ${MIN_VAULT_PASSWORD_LEN} characters`}
                  autocomplete="new-password"
                  disabled={!props.hostOnline() || p.secretsSaving()}
                  dataAttr="setup-password"
                />

                <PasswordField
                  id="rc-secret-setup-confirm"
                  label="Confirm password"
                  value={setupConfirm()}
                  onInput={(v) => {
                    setSetupConfirm(v);
                    if (setupError()) setSetupError("");
                  }}
                  placeholder="Re-enter vault password"
                  autocomplete="new-password"
                  disabled={!props.hostOnline() || p.secretsSaving()}
                  dataAttr="setup-confirm"
                />

                <Show when={setupValidationError() || setupError()}>
                  <div
                    role="alert"
                    data-secret-setup-error
                    class="flex items-start gap-1.5 text-xs text-danger"
                  >
                    <Iconify icon="iconoven:alert-circle" size={13} class="mt-0.5 shrink-0" />
                    <span>{setupValidationError() || setupError()}</span>
                  </div>
                </Show>

                <div class="pt-1">
                  <Button
                    type="submit"
                    variant="primary"
                    size="sm"
                    loading={p.secretsSaving()}
                    disabled={!canCreateVault()}
                    class="w-full justify-center"
                  >
                    Create encrypted vault
                  </Button>
                </div>

                <p class="text-2xs text-fg-muted leading-snug">
                  Your decrypted secrets stay in daemon memory only while unlocked and are never written in plaintext to disk or transcripts.
                </p>
              </div>
            </form>
          </div>
        </Show>

        {/* State 2: Locked — Unlock vault or Reset */}
        <Show when={isLocked()}>
          <div data-secrets-state="locked" class="mx-auto max-w-md py-6 sm:py-10">
            <div class="rc-inventory-card rc-inventory-form overflow-hidden">
              <form onSubmit={(e) => void handleUnlockSubmit(e)}>
                <div class="px-5 pt-6 pb-4 text-center space-y-2.5 border-b border-border-subtle">
                  <div class="flex justify-center">
                    <InventoryIconTile icon="iconoven:lock" tone="amber" />
                  </div>
                  <div class="space-y-1">
                    <h2 class="text-sm font-medium text-fg">Secrets vault is locked</h2>
                    <p class="text-xs text-fg-secondary leading-relaxed">
                      Enter your vault password to unlock secrets for editing and tool execution on this host.
                    </p>
                  </div>
                </div>

                <div class="px-5 py-4 space-y-3">
                  <PasswordField
                    id="rc-secret-unlock-password"
                    label="Vault password"
                    value={unlockPassword()}
                    onInput={(v) => {
                      setUnlockPassword(v);
                      if (unlockError()) setUnlockError("");
                    }}
                    placeholder="Enter vault password"
                    autocomplete="current-password"
                    disabled={!props.hostOnline() || p.secretsSaving()}
                    dataAttr="unlock-password"
                  />

                  <Show when={unlockError()}>
                    <div
                      role="alert"
                      data-secret-unlock-error
                      class="flex items-start gap-1.5 text-xs text-danger"
                    >
                      <Iconify icon="iconoven:alert-circle" size={13} class="mt-0.5 shrink-0" />
                      <span>{unlockError()}</span>
                    </div>
                  </Show>

                  <Button
                    type="submit"
                    variant="primary"
                    size="sm"
                    loading={p.secretsSaving()}
                    disabled={!props.hostOnline() || !unlockPassword()}
                    class="w-full justify-center"
                  >
                    Unlock vault
                  </Button>
                </div>
              </form>

              <div class="border-t border-border-subtle bg-surface-subtle/40 px-5 py-3">
                <SecretVaultForgotControls
                  disabled={!props.hostOnline()}
                  busy={p.secretsSaving()}
                  onConfirmReset={handleResetVault}
                />
              </div>
            </div>
          </div>
        </Show>

        {/* State 3: Unlocked — Full List | Raw text Secrets Manager */}
        <Show when={isUnlocked()}>
          <div data-secrets-state="unlocked" class="space-y-4">
            {/* Subtle placeholder info strip */}
            <div class="flex items-start gap-2.5 rounded-xl border border-border-subtle bg-surface-subtle/60 px-3.5 py-2.5 text-xs text-fg-secondary">
              <Iconify icon="iconoven:key" size={14} class="mt-0.5 shrink-0 text-fg-muted" />
              <div class="min-w-0 flex-1 leading-relaxed">
                {"Reference a secret in chat with "}
                <button
                  type="button"
                  ref={press}
                  data-secret-example-copy
                  onClick={() => void copyExamplePlaceholder()}
                  data-rc-tip={exampleCopied() ? "Copied" : `Copy ${EXAMPLE_PLACEHOLDER}`}
                  class="inline-flex items-center gap-1 rounded-inner border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg hover:border-border-strong hover:bg-surface-muted transition-colors cursor-pointer align-baseline"
                >
                  <span>{EXAMPLE_PLACEHOLDER}</span>
                  <Iconify
                    icon={exampleCopied() ? "iconoven:check" : "iconoven:copy"}
                    size={10}
                    class={exampleCopied() ? "text-success shrink-0" : "text-fg-muted shrink-0"}
                  />
                </button>{". Values stay encrypted on your machine, are substituted transparently at tool execution time, and are redacted from tool outputs. The agent only learns about a placeholder when you mention it in chat."}
              </div>
            </div>

            <Show when={p.secretsError()}>
              <Alert
                tone="danger"
                action={
                  <Show when={props.hostOnline()}>
                    <Button
                      variant="secondary"
                      size="xs"
                      onClick={() => void p.fetchSecrets()}
                    >
                      Retry
                    </Button>
                  </Show>
                }
              >
                {p.secretsError()}
              </Alert>
            </Show>

            {/* Controls Row */}
            <Show
              when={viewMode() === "list" && p.secrets().length > 0}
              fallback={
                <div class="flex flex-wrap items-center justify-between gap-2">
                  <span class="text-xs text-fg-muted tabular-nums">
                    {p.secrets().length} {p.secrets().length === 1 ? "secret" : "secrets"}
                  </span>
                  <div class="flex flex-wrap items-center gap-1.5">
                    {vaultControls()}
                  </div>
                </div>
              }
            >
              <InventorySearch
                label="Search secrets"
                placeholder="Search secrets…"
                clearLabel="Clear secret search"
                value={query()}
                onChange={setQuery}
              >
                {vaultControls()}
              </InventorySearch>
            </Show>

            {/* Inline Change Password Panel */}
            <Show when={changePwOpen()}>
              <form
                data-secret-change-password-form
                onSubmit={(e) => void handleChangePasswordSubmit(e)}
                onKeyDown={(e) => {
                  if (e.key === "Escape") {
                    e.stopPropagation();
                    closeChangePasswordPanel();
                  }
                }}
                class="rc-inventory-card rc-inventory-form overflow-hidden"
              >
                <div class="rc-section-strip flex items-center justify-between gap-2 border-b border-border-subtle px-4 py-2">
                  <h3 class="rc-section-strip-title">Change vault password</h3>
                  <span class="text-2xs text-fg-muted">Re-encrypts vault on host</span>
                </div>

                <div class="px-4 py-3.5 space-y-3">
                  <div class="grid grid-cols-1 sm:grid-cols-3 gap-3">
                    <PasswordField
                      id="rc-secret-current-pw"
                      label="Current password"
                      value={currentPassword()}
                      onInput={(v) => {
                        setCurrentPassword(v);
                        if (changePwError()) setChangePwError("");
                      }}
                      placeholder="Current password"
                      autocomplete="current-password"
                      disabled={!props.hostOnline() || p.secretsSaving()}
                      dataAttr="current-password"
                    />
                    <PasswordField
                      id="rc-secret-new-pw"
                      label="New password"
                      value={newPassword()}
                      onInput={(v) => {
                        setNewPassword(v);
                        if (changePwError()) setChangePwError("");
                      }}
                      placeholder={`At least ${MIN_VAULT_PASSWORD_LEN} characters`}
                      autocomplete="new-password"
                      disabled={!props.hostOnline() || p.secretsSaving()}
                      dataAttr="new-password"
                    />
                    <PasswordField
                      id="rc-secret-confirm-new-pw"
                      label="Confirm new password"
                      value={confirmNewPassword()}
                      onInput={(v) => {
                        setConfirmNewPassword(v);
                        if (changePwError()) setChangePwError("");
                      }}
                      placeholder="Re-enter new password"
                      autocomplete="new-password"
                      disabled={!props.hostOnline() || p.secretsSaving()}
                      dataAttr="confirm-new-password"
                    />
                  </div>

                  <Show when={changePwValidationError() || changePwError()}>
                    <div
                      role="alert"
                      data-secret-change-password-error
                      class="flex items-start gap-1.5 text-xs text-danger"
                    >
                      <Iconify icon="iconoven:alert-circle" size={13} class="mt-0.5 shrink-0" />
                      <span>{changePwValidationError() || changePwError()}</span>
                    </div>
                  </Show>
                </div>

                <div class="flex items-center justify-end gap-2 border-t border-border-subtle bg-surface-subtle/40 px-4 py-2.5">
                  <Button
                    variant="ghost"
                    size="xs"
                    disabled={p.secretsSaving()}
                    onClick={closeChangePasswordPanel}
                  >
                    Cancel
                  </Button>
                  <Button
                    type="submit"
                    variant="primary"
                    size="xs"
                    loading={p.secretsSaving()}
                    disabled={!canChangePassword()}
                  >
                    Update password
                  </Button>
                </div>
              </form>
            </Show>

            {/* Mode A: List (Form) Mode */}
            <Show when={viewMode() === "list"}>
              {/* Inline Add / Edit Secret Card */}
              <Show when={formOpen()}>
                <form
                  data-secret-form
                  onSubmit={(e) => void handleInlineFormSubmit(e)}
                  onKeyDown={(e) => {
                    if (e.key === "Escape") {
                      e.stopPropagation();
                      closeInlineForm();
                    }
                  }}
                  class="rc-inventory-card rc-inventory-form overflow-hidden"
                >
                  <div class="rc-section-strip flex items-center justify-between gap-2 border-b border-border-subtle px-4 py-2">
                    <h3 class="rc-section-strip-title">
                      {editingOriginalName() ? `Edit ${editingOriginalName()}` : "Add secret"}
                    </h3>
                    <span class="text-2xs text-fg-muted">Encrypted on host</span>
                  </div>

                  <div class="px-4 py-3.5 space-y-3">
                    <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
                      <div class="space-y-1">
                        <label for="rc-secret-name-input" class="block text-xs font-medium text-fg-secondary">
                          Key name
                        </label>
                        <input
                          id="rc-secret-name-input"
                          ref={(el) => {
                            nameInputEl = el;
                          }}
                          data-secret-name-input
                          type="text"
                          autocomplete="off"
                          spellcheck={false}
                          disabled={!props.hostOnline() || p.secretsSaving()}
                          value={draftName()}
                          onInput={(e) => setDraftName(e.currentTarget.value)}
                          placeholder="MY_API_KEY"
                          class={`h-8 w-full rounded-lg border bg-surface px-2.5 font-mono text-xs text-fg placeholder:text-fg-muted focus:outline-none disabled:opacity-50 ${
                            draftNameError()
                              ? "border-danger focus:border-danger"
                              : "border-border-strong focus:border-accent"
                          }`}
                        />
                        <Show when={draftNamePreview()}>
                          {(preview) => (
                            <div
                              data-secret-name-preview
                              class="flex items-center gap-1.5 text-2xs text-fg-muted"
                            >
                              <span>Normalized:</span>
                              <code class="rounded-inner border border-border bg-surface-subtle px-1.5 py-px font-mono text-fg">
                                {preview()}
                              </code>
                            </div>
                          )}
                        </Show>
                        <Show when={draftNameError()}>
                          {(err) => (
                            <div
                              role="alert"
                              data-secret-name-error
                              class="flex items-start gap-1.5 text-2xs text-danger"
                            >
                              <Iconify icon="iconoven:alert-circle" size={12} class="mt-0.5 shrink-0" />
                              <span>{err()}</span>
                            </div>
                          )}
                        </Show>
                      </div>

                      <div class="space-y-1">
                        <label for="rc-secret-value-input" class="block text-xs font-medium text-fg-secondary">
                          Value
                        </label>
                        <div class="relative min-w-0">
                          <input
                            id="rc-secret-value-input"
                            data-secret-value-input
                            type={draftValueVisible() ? "text" : "password"}
                            autocomplete="off"
                            spellcheck={false}
                            disabled={!props.hostOnline() || p.secretsSaving()}
                            value={draftValue()}
                            onInput={(e) => setDraftValue(e.currentTarget.value)}
                            placeholder="Enter secret value…"
                            class={`h-8 w-full rounded-lg border bg-surface pl-2.5 pr-8 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:outline-none disabled:opacity-50 ${
                              draftValueError()
                                ? "border-danger focus:border-danger"
                                : "border-border-strong focus:border-accent"
                            }`}
                          />
                          <button
                            type="button"
                            ref={press}
                            onClick={() => setDraftValueVisible((v) => !v)}
                            class="absolute right-1 top-1/2 -translate-y-1/2 inline-flex h-6 w-6 items-center justify-center rounded-md text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                            aria-label={draftValueVisible() ? "Hide secret value" : "Show secret value"}
                            data-rc-tip={draftValueVisible() ? "Hide value" : "Show value"}
                          >
                            <Iconify
                              icon={draftValueVisible() ? "iconoven:eye-off" : "iconoven:eye"}
                              size={13}
                            />
                          </button>
                        </div>
                        <Show when={draftValueError()}>
                          {(err) => (
                            <div role="alert" class="flex items-start gap-1.5 text-2xs text-danger">
                              <Iconify icon="iconoven:alert-circle" size={12} class="mt-0.5 shrink-0" />
                              <span>{err()}</span>
                            </div>
                          )}
                        </Show>
                        <Show when={!draftValueError() && draftShortWarning()}>
                          {(warn) => (
                            <div
                              role="status"
                              data-secret-short-warning
                              class="flex items-start gap-1.5 text-2xs text-warning"
                            >
                              <Iconify icon="iconoven:alert-triangle" size={12} class="mt-0.5 shrink-0" />
                              <span>{warn()}</span>
                            </div>
                          )}
                        </Show>
                      </div>
                    </div>

                    <div class="flex items-center justify-between gap-3 rounded-lg border border-border-subtle bg-surface-subtle/50 px-3 py-2">
                      <div class="min-w-0">
                        <div class="text-xs font-medium text-fg">Ask before use</div>
                        <p class="text-2xs text-fg-muted">
                          Prompt for approval when a tool uses this secret
                        </p>
                      </div>
                      <Switch
                        checked={draftAsk()}
                        disabled={!props.hostOnline() || p.secretsSaving()}
                        ariaLabel="Ask before use"
                        onChange={setDraftAsk}
                      />
                    </div>
                  </div>

                  <div class="flex items-center justify-end gap-2 border-t border-border-subtle bg-surface-subtle/40 px-4 py-2.5">
                    <Button
                      variant="ghost"
                      size="xs"
                      disabled={p.secretsSaving()}
                      onClick={closeInlineForm}
                    >
                      Cancel
                    </Button>
                    <Button
                      type="submit"
                      variant="primary"
                      size="xs"
                      loading={p.secretsSaving()}
                      disabled={!canSaveInlineForm()}
                    >
                      Save
                    </Button>
                  </div>
                </form>
              </Show>

              {/* Secrets list or Empty State */}
              <Show
                when={p.secrets().length > 0}
                fallback={
                  <Show when={!formOpen()}>
                    <div class="py-10 px-4">
                      <EmptyState
                        icon="iconoven:key"
                        title="No secrets yet"
                        hint="Store API keys and tokens in your encrypted host vault and reference them with $[SECRET:NAME]$."
                        action={
                          <div class="flex flex-wrap items-center justify-center gap-2">
                            <Button
                              variant="primary"
                              size="sm"
                              disabled={!props.hostOnline()}
                              onClick={openAddForm}
                            >
                              <Iconify icon="iconoven:plus" size={14} />
                              <span>Add secret</span>
                            </Button>
                            <Button
                              variant="secondary"
                              size="sm"
                              disabled={!props.hostOnline()}
                              onClick={enterRawMode}
                            >
                              <Iconify icon="iconoven:file-text" size={14} />
                              <span>Edit as raw text</span>
                            </Button>
                          </div>
                        }
                      />
                    </div>
                  </Show>
                }
              >
                <Show
                  when={filteredSecrets().length > 0}
                  fallback={
                    <div class="py-10 px-4">
                      <EmptyState
                        icon="iconoven:empty-state"
                        title={`No secrets match '${query().trim()}'`}
                        hint="Try clearing your search."
                        action={
                          <Button
                            variant="secondary"
                            size="sm"
                            onClick={() => setQuery("")}
                          >
                            Clear search
                          </Button>
                        }
                      />
                    </div>
                  }
                >
                  <div class="rc-inventory-card divide-y divide-border-subtle">
                    <For each={filteredSecretNames()}>
                      {(secretName) => {
                        const entry = () => secretByName().get(secretName);
                        const isRevealed = () => Boolean(revealed()[secretName]);
                        const placeholder = formatSecretPlaceholder(secretName);
                        const isCopied = () => copiedKey() === secretName;
                        return (
                          <Show when={entry()}>
                            {(resolved) => (
                              <div
                                data-secret-row={secretName}
                                class="rc-inventory-row flex min-w-0 items-center gap-3 px-4 py-3 hover:bg-surface-subtle/70 transition-colors"
                              >
                                <div class="rc-row-main flex min-w-0 flex-1 items-center gap-3">
                                  <InventoryIconTile
                                    icon="iconoven:key"
                                    tone={resolved().ask ? "amber" : "neutral"}
                                  />
                                  <div class="min-w-0 flex-1">
                                    <div class="flex items-center gap-x-2 gap-y-0.5 flex-wrap min-w-0">
                                      <span
                                        data-secret-key={secretName}
                                        data-rc-tip={secretName.length > 24 ? secretName : undefined}
                                        class="font-mono text-xs font-medium text-fg min-w-0 max-w-full truncate"
                                      >
                                        {secretName}
                                      </span>
                                      <Show when={resolved().ask}>
                                        <span
                                          data-secret-ask-badge
                                          class="rc-status-pill"
                                          data-tone="warning"
                                          data-rc-tip="Prompts for approval when a tool uses this secret"
                                        >
                                          <Iconify icon="iconoven:shield-alert" size={11} class="shrink-0" />
                                          <span>Ask</span>
                                        </span>
                                      </Show>
                                    </div>
                                    <div class="mt-0.5 flex items-center gap-1 min-w-0">
                                      <span
                                        data-secret-value={secretName}
                                        data-revealed={isRevealed() ? "true" : "false"}
                                        class={`font-mono text-xs truncate min-w-0 ${
                                          isRevealed()
                                            ? "text-fg-secondary select-all"
                                            : "text-fg-muted tracking-widest select-none"
                                        }`}
                                      >
                                        {isRevealed() ? resolved().value : "••••••••••••"}
                                      </span>
                                      <button
                                        type="button"
                                        ref={press}
                                        data-secret-reveal={secretName}
                                        aria-label={
                                          isRevealed()
                                            ? `Hide value for ${secretName}`
                                            : `Show value for ${secretName}`
                                        }
                                        aria-pressed={isRevealed()}
                                        data-rc-tip={isRevealed() ? "Hide value" : "Show value"}
                                        onClick={() => toggleReveal(secretName)}
                                        class="ui-icon-button h-6 w-6 shrink-0 rounded-md text-fg-muted hover:bg-surface-muted hover:text-fg"
                                      >
                                        <Iconify
                                          icon={isRevealed() ? "iconoven:eye-off" : "iconoven:eye"}
                                          size={12}
                                        />
                                      </button>
                                    </div>
                                  </div>
                                </div>

                                <div class="rc-inventory-actions flex shrink-0 items-center gap-1">
                                  <button
                                    type="button"
                                    ref={press}
                                    data-secret-copy={secretName}
                                    onClick={() => void copyPlaceholder(secretName)}
                                    class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg"
                                    aria-label={`Copy ${placeholder}`}
                                    data-rc-tip={isCopied() ? "Copied" : `Copy ${placeholder}`}
                                  >
                                    <Iconify
                                      icon={isCopied() ? "iconoven:check" : "iconoven:copy"}
                                      size={13}
                                      class={isCopied() ? "text-success" : ""}
                                    />
                                  </button>
                                  <span
                                    data-secret-ask-toggle={secretName}
                                    data-rc-tip={
                                      resolved().ask ? "Ask before use: On" : "Ask before use: Off"
                                    }
                                    class="inline-flex items-center px-0.5"
                                  >
                                    <Switch
                                      checked={resolved().ask}
                                      disabled={!props.hostOnline() || p.secretsSaving()}
                                      ariaLabel={`Ask before use for ${secretName}`}
                                      onChange={(next) => void handleToggleAsk(resolved(), next)}
                                    />
                                  </span>
                                  <button
                                    type="button"
                                    ref={press}
                                    data-secret-edit={secretName}
                                    disabled={!props.hostOnline() || p.secretsSaving()}
                                    onClick={() => openEditForm(resolved())}
                                    class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg disabled:opacity-45"
                                    aria-label={`Edit ${secretName}`}
                                    data-rc-tip="Edit secret"
                                  >
                                    <Iconify icon="iconoven:pencil" size={13} />
                                  </button>
                                  <RowConfirmDelete
                                    ariaLabel={`Delete ${secretName}`}
                                    tip="Delete secret"
                                    question={`Delete ${secretName}?`}
                                    confirmLabel="Delete"
                                    disabled={!props.hostOnline() || p.secretsSaving()}
                                    onConfirm={() => handleDeleteSecret(secretName)}
                                  />
                                </div>
                              </div>
                            )}
                          </Show>
                        );
                      }}
                    </For>
                  </div>
                </Show>
              </Show>
            </Show>

            {/* Mode B: Raw Text Mode (NAME=VALUE / NAME:VALUE) */}
            <Show when={viewMode() === "raw"}>
              <div data-secrets-raw-editor class="rc-inventory-card overflow-hidden">
                {/* Inline Syntax Legend Pill Strip */}
                <div class="rc-section-strip flex flex-wrap items-center justify-between gap-2 border-b border-border-subtle px-3.5 py-2">
                  <div class="flex flex-wrap items-center gap-x-3 gap-y-1 text-2xs text-fg-secondary">
                    <span class="inline-flex items-center gap-1">
                      <code class="shrink-0 whitespace-nowrap rounded-inner border border-border bg-surface px-1.5 py-px font-mono text-fg">
                        NAME=VALUE
                      </code>
                      <span class="text-fg-muted">auto-substitute</span>
                    </span>
                    <span class="inline-flex items-center gap-1">
                      <code class="shrink-0 whitespace-nowrap rounded-inner border border-border bg-surface px-1.5 py-px font-mono text-fg">
                        NAME:VALUE
                      </code>
                      <span class="text-fg-muted">ask before use</span>
                    </span>
                    <span class="inline-flex items-center gap-1">
                      <code class="shrink-0 whitespace-nowrap rounded-inner border border-border bg-surface px-1.5 py-px font-mono text-fg">
                        # comment
                      </code>
                      <span class="text-fg-muted">
                        ignored · ASCII keys auto-convert to SCREAMING_SNAKE_CASE
                      </span>
                    </span>
                  </div>

                  <button
                    type="button"
                    ref={press}
                    data-secrets-raw-blur-toggle
                    aria-pressed={rawBlurred()}
                    onClick={() => setRawBlurred((v) => !v)}
                    class="inline-flex h-6 shrink-0 items-center gap-1 rounded-md border border-border bg-surface px-2 text-2xs font-medium text-fg-secondary hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                    data-rc-tip={
                      rawBlurred() ? "Show raw secret values" : "Blur values for screen sharing"
                    }
                  >
                    <Iconify icon={rawBlurred() ? "iconoven:eye" : "iconoven:eye-off"} size={12} />
                    <span>{rawBlurred() ? "Show values" : "Blur values"}</span>
                  </button>
                </div>

                {/* Monospace Raw Textarea */}
                <div class="p-3">
                  <textarea
                    data-secrets-raw-textarea
                    aria-label="Secrets raw text"
                    spellcheck={false}
                    autocomplete="off"
                    autocapitalize="off"
                    rows={11}
                    disabled={!props.hostOnline() || p.secretsSaving()}
                    value={rawText()}
                    onInput={(e) => {
                      const val = e.currentTarget.value;
                      setRawText(val);
                      setRawDirty(val !== formatRawSecretsText(p.secrets()));
                      if (pendingSwitchToList()) setPendingSwitchToList(false);
                    }}
                    placeholder={"# One secret per line\nOPENAI_API_KEY=sk-...\nPROD_DEPLOY_TOKEN:tok_..."}
                    class={`w-full min-h-56 rounded-lg border border-border-strong bg-surface-subtle/50 px-3.5 py-3 font-mono text-xs leading-relaxed text-fg placeholder:text-fg-muted focus:border-accent focus:outline-none resize-y disabled:opacity-50 ${
                      rawBlurred() ? "rc-secrets-raw-blurred" : ""
                    }`}
                  />
                </div>

                {/* Live Line-Numbered Validation Errors */}
                <Show when={rawErrors().length > 0}>
                  <div
                    role="alert"
                    data-secrets-raw-errors
                    class="border-t border-danger/25 bg-danger-subtle/35 px-3.5 py-2.5 space-y-1"
                  >
                    <For each={rawErrors()}>
                      {(err) => (
                        <div class="flex items-start gap-2 text-xs text-danger">
                          <Iconify icon="iconoven:alert-circle" size={13} class="mt-0.5 shrink-0" />
                          <span>
                            <span class="font-mono font-medium">Line {err.line}:</span> {err.message}
                          </span>
                        </div>
                      )}
                    </For>
                  </div>
                </Show>

                {/* Non-Blocking Short Value Warnings */}
                <Show when={rawErrors().length === 0 && rawShortWarnings().length > 0}>
                  <div
                    role="status"
                    data-secrets-raw-warnings
                    class="border-t border-warning/25 bg-warning-subtle/30 px-3.5 py-2 space-y-1"
                  >
                    <For each={rawShortWarnings()}>
                      {(item) => (
                        <div class="flex items-start gap-2 text-2xs text-warning">
                          <Iconify icon="iconoven:alert-triangle" size={12} class="mt-0.5 shrink-0" />
                          <span>
                            <span class="font-mono font-medium">{item.name}:</span> {item.warning}
                          </span>
                        </div>
                      )}
                    </For>
                  </div>
                </Show>

                {/* Unsaved changes guard when switching back to List */}
                <Show when={pendingSwitchToList() && rawDirty()}>
                  <div
                    role="status"
                    data-secrets-unsaved-prompt
                    class="flex flex-wrap items-center justify-between gap-2 border-t border-border-subtle bg-surface-subtle/70 px-3.5 py-2 text-xs text-fg-secondary"
                  >
                    <span>You have unsaved changes. Save or discard before switching to List view.</span>
                    <div class="flex items-center gap-1.5 shrink-0">
                      <Button
                        variant="ghost"
                        size="xs"
                        onClick={() => setPendingSwitchToList(false)}
                      >
                        Stay
                      </Button>
                      <Button
                        variant="secondary"
                        size="xs"
                        onClick={() => discardRaw(true)}
                      >
                        Discard & switch
                      </Button>
                      <Show when={parsedRaw().ok}>
                        <Button
                          variant="primary"
                          size="xs"
                          loading={p.secretsSaving()}
                          disabled={!props.hostOnline()}
                          onClick={() => void saveRaw(true)}
                        >
                          Save & switch
                        </Button>
                      </Show>
                    </div>
                  </div>
                </Show>

                {/* Raw Editor Footer */}
                <div class="flex flex-wrap items-center justify-between gap-2 border-t border-border-subtle bg-surface-subtle/40 px-3.5 py-2.5">
                  <div class="flex items-center gap-2 text-2xs">
                    <Show
                      when={parsedRaw().ok}
                      fallback={
                        <span class="text-danger tabular-nums">
                          {rawErrors().length} {rawErrors().length === 1 ? "error" : "errors"}
                        </span>
                      }
                    >
                      <Show
                        when={rawDirty()}
                        fallback={
                          <span class="text-fg-muted tabular-nums">
                            {rawEntryCount()} {rawEntryCount() === 1 ? "secret" : "secrets"}
                          </span>
                        }
                      >
                        <span
                          data-secrets-dirty
                          class="inline-flex items-center gap-1.5 text-warning"
                        >
                          <span class="size-1.5 rounded-full bg-warning" aria-hidden="true" />
                          <span>Unsaved changes</span>
                        </span>
                      </Show>
                    </Show>
                  </div>

                  <div class="flex items-center gap-2">
                    <Button
                      variant="ghost"
                      size="xs"
                      disabled={!rawDirty() || p.secretsSaving()}
                      onClick={() => discardRaw(false)}
                    >
                      Discard
                    </Button>
                    <Button
                      variant="primary"
                      size="xs"
                      loading={p.secretsSaving()}
                      disabled={!props.hostOnline() || !rawDirty() || !parsedRaw().ok}
                      onClick={() => void saveRaw(false)}
                    >
                      Save changes
                    </Button>
                  </div>
                </div>
              </div>
            </Show>
          </div>
        </Show>
      </Show>
    </div>
  );
}
