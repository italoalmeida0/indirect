import {
  createEffect,
  createMemo,
  createSignal,
  For,
  on,
  onCleanup,
  Show,
  useContext,
} from "solid-js";
import { api } from "../../api";
import { Icon as Iconify } from "../../components/icon";
import { Button } from "../../ds/components/button";
import { Spinner } from "../../ds/components/controls";
import { Dialog } from "../../ds/components/dialog";
import { press } from "../../ds/motion/press";
import { renderGoogleButton } from "../../google";
import { HostCtx, useHost, usePluginsCtx } from "../ctx";
import { formatSecretPlaceholder } from "../utils/secrets";
import { InventoryIconTile } from "./plugins/Inventory";

const RESET_VAULT_COOLDOWN_SECONDS = 5;
const MIN_VAULT_PASSWORD_LEN = 6;

export interface SecretVaultUnlockRequest {
  reason: "prompt" | "tool";
  secretNames: string[];
  toolName?: string;
  requestId?: string;
  sessionId?: string;
}

interface RecoveryStatusResponse {
  available: boolean;
  keyId?: string;
  updatedAt?: number;
  methods?: {
    password?: boolean;
    google?: boolean;
    googleClientId?: string | null;
    sso?: boolean;
    ssoFresh?: boolean;
    totpRequired?: boolean;
  };
}

/**
 * Shared "Forgot your password?" footer controls for both Addons -> Secrets
 * locked card and the unlock-on-use modal:
 *  1. **Recover with account** (primary): verifies the user's gateway login
 *     (account password, Google Sign-In, SSO + optional 2FA) to retrieve the
 *     split-trust recovery key and set a new vault password preserving 100%
 *     of stored secrets.
 *  2. **Reset vault** (fallback): mandatory 5-second countdown safeguard
 *     before permanently erasing the vault.
 */
export function SecretVaultForgotControls(props: {
  disabled?: boolean;
  busy?: boolean;
  hostId?: string;
  onRecovered?: () => void;
  onConfirmReset: () => void | Promise<void>;
  cooldownSeconds?: number;
}) {
  const plugins = usePluginsCtx();
  const hostCtx = useContext(HostCtx);
  const resolvedHostId = () => props.hostId || hostCtx?.activeHostId() || "";

  const totalSeconds = () => Math.max(1, props.cooldownSeconds ?? RESET_VAULT_COOLDOWN_SECONDS);
  const [panel, setPanel] = createSignal<"closed" | "recover" | "reset">("closed");

  // 5-second destructive reset countdown state
  const [remaining, setRemaining] = createSignal(totalSeconds());
  let timer: ReturnType<typeof setInterval> | undefined;

  // Gateway account recovery state
  const [recLoading, setRecLoading] = createSignal(false);
  const [recStatus, setRecStatus] = createSignal<RecoveryStatusResponse | null>(null);
  const [recError, setRecError] = createSignal("");
  const [acctPassword, setAcctPassword] = createSignal("");
  const [showAcctPw, setShowAcctPw] = createSignal(false);
  const [totpCode, setTotpCode] = createSignal("");
  const [verifying, setVerifying] = createSignal(false);

  // Step 2: recovery key held strictly in memory until new vault password applied or panel closed
  const [recoveryKey, setRecoveryKey] = createSignal("");
  const [newVaultPw, setNewVaultPw] = createSignal("");
  const [confirmVaultPw, setConfirmVaultPw] = createSignal("");
  const [showNewPw, setShowNewPw] = createSignal(false);
  const [applyingRecovery, setApplyingRecovery] = createSignal(false);

  const [googleBtnHost, setGoogleBtnHost] = createSignal<HTMLDivElement | undefined>(undefined);

  function stopCountdown() {
    if (timer !== undefined) {
      clearInterval(timer);
      timer = undefined;
    }
  }

  function resetRecoverySignals() {
    setRecLoading(false);
    setRecStatus(null);
    setRecError("");
    setAcctPassword("");
    setShowAcctPw(false);
    setTotpCode("");
    setVerifying(false);
    setRecoveryKey("");
    setNewVaultPw("");
    setConfirmVaultPw("");
    setShowNewPw(false);
    setApplyingRecovery(false);
  }

  function closePanel() {
    stopCountdown();
    setRemaining(totalSeconds());
    resetRecoverySignals();
    setPanel("closed");
  }

  function openReset() {
    if (props.disabled || props.busy) return;
    stopCountdown();
    resetRecoverySignals();
    const initial = totalSeconds();
    setRemaining(initial);
    setPanel("reset");
    timer = setInterval(() => {
      setRemaining((prev) => {
        if (prev <= 1) {
          stopCountdown();
          return 0;
        }
        return prev - 1;
      });
    }, 1000);
  }

  async function openRecover() {
    if (props.disabled || props.busy) return;
    stopCountdown();
    resetRecoverySignals();
    setPanel("recover");
    const hid = resolvedHostId();
    if (!hid) {
      setRecError("Host unavailable for account recovery.");
      return;
    }
    setRecLoading(true);
    try {
      const data = await api<RecoveryStatusResponse>(
        "GET",
        `/api/indirect-code/hosts/${encodeURIComponent(hid)}/vault-recovery/status`,
      );
      if (panel() !== "recover") return;
      setRecStatus(data);
    } catch (err) {
      if (panel() !== "recover") return;
      setRecError(err instanceof Error ? err.message : "Could not check account recovery status.");
    } finally {
      if (panel() === "recover") setRecLoading(false);
    }
  }

  async function retrieveRecoveryKey(body: Record<string, string>) {
    const hid = resolvedHostId();
    if (!hid || verifying()) return;
    setVerifying(true);
    setRecError("");
    try {
      const data = await api<{ recoveryKey?: string }>(
        "POST",
        `/api/indirect-code/hosts/${encodeURIComponent(hid)}/vault-recovery/retrieve`,
        body,
      );
      if (!data?.recoveryKey) {
        setRecError("Recovery key was not returned by the gateway.");
        return;
      }
      setAcctPassword("");
      setTotpCode("");
      setRecoveryKey(data.recoveryKey);
    } catch (err) {
      setRecError(err instanceof Error ? err.message : "Account verification failed.");
    } finally {
      setVerifying(false);
    }
  }

  // Mount Google Sign-In button lazily when Google method is available in Step 1.
  // Track recLoading() AND the signal-backed host element so mounting the host
  // div after the async status fetch settles reliably triggers GSI rendering.
  const googleMountTarget = createMemo<{ el: HTMLDivElement; clientId: string } | null>(
    () => {
      const hostEl = googleBtnHost();
      const isRecoverStep1 = panel() === "recover" && !recLoading() && !recoveryKey();
      const status = recStatus();
      const clientId =
        status?.available && status.methods?.google ? status.methods.googleClientId : null;
      if (!isRecoverStep1 || !clientId || !hostEl) return null;
      return { el: hostEl, clientId };
    },
    null,
    {
      equals: (a, b) =>
        a === b || (Boolean(a && b) && a!.el === b!.el && a!.clientId === b!.clientId),
    },
  );

  createEffect(() => {
    const target = googleMountTarget();
    if (!target) return;
    const ac = new AbortController();
    onCleanup(() => ac.abort());
    void renderGoogleButton(
      target.el,
      target.clientId,
      (idToken) => {
        if (ac.signal.aborted) return;
        const needTotp = Boolean(recStatus()?.methods?.totpRequired);
        const code = totpCode().trim();
        if (needTotp && !code) {
          setRecError("Enter your two-factor authentication code before verifying with Google.");
          return;
        }
        void retrieveRecoveryKey({
          method: "google",
          idToken,
          ...(code ? { totpCode: code } : {}),
        });
      },
      { signal: ac.signal },
    ).catch(() => {
      if (ac.signal.aborted) return;
      setRecError("Could not load Google sign-in button.");
    });
  });

  onCleanup(() => {
    stopCountdown();
    setRecoveryKey("");
  });

  const progressPct = createMemo(() => {
    const total = totalSeconds();
    const rem = remaining();
    return Math.max(0, Math.min(100, Math.round(((total - rem) / total) * 100)));
  });

  const newPwValidationError = createMemo(() => {
    const pw = newVaultPw();
    const cf = confirmVaultPw();
    if (pw.length > 0 && pw.length < MIN_VAULT_PASSWORD_LEN) {
      return `Password must be at least ${MIN_VAULT_PASSWORD_LEN} characters.`;
    }
    if (cf.length > 0 && pw !== cf) {
      return "Passwords do not match.";
    }
    return "";
  });

  const canApplyNewPw = createMemo(
    () =>
      !props.disabled &&
      !applyingRecovery() &&
      Boolean(recoveryKey()) &&
      newVaultPw().length >= MIN_VAULT_PASSWORD_LEN &&
      newVaultPw() === confirmVaultPw(),
  );

  async function handleVerifyPasswordOrSso(e: Event) {
    e.preventDefault();
    const methods = recStatus()?.methods;
    const code = totpCode().trim();
    if (methods?.totpRequired && !code) {
      setRecError("Enter your two-factor authentication code.");
      return;
    }
    if (methods?.password) {
      if (!acctPassword()) {
        setRecError("Enter your account password.");
        return;
      }
      await retrieveRecoveryKey({
        method: "password",
        password: acctPassword(),
        ...(code ? { totpCode: code } : {}),
      });
      return;
    }
    if (methods?.sso) {
      await retrieveRecoveryKey({
        method: "sso",
        ...(code ? { totpCode: code } : {}),
      });
    }
  }

  async function handleApplyRecovery(e: Event) {
    e.preventDefault();
    if (!canApplyNewPw()) return;
    setApplyingRecovery(true);
    setRecError("");
    const key = recoveryKey();
    const pw = newVaultPw();
    const res = await plugins.recoverSecretsVault(key, pw);
    setApplyingRecovery(false);
    if (res.ok) {
      closePanel();
      props.onRecovered?.();
    } else {
      setRecError(res.error || "Could not recover vault with this recovery key.");
    }
  }

  async function handleConfirmReset() {
    if (remaining() > 0 || props.disabled || props.busy) return;
    await props.onConfirmReset();
    closePanel();
  }

  return (
    <div data-secret-reset-control class="w-full">
      <Show when={panel() === "closed"}>
        <div class="flex flex-wrap items-center justify-between gap-2">
          <span
            class="text-2xs text-fg-muted"
            data-rc-tip="Recover your vault using your account login without losing secrets, or reset to start fresh."
          >
            Forgot your password?
          </span>
          <div class="flex items-center gap-1.5">
            <button
              type="button"
              ref={press}
              data-secret-recover-trigger
              disabled={props.disabled || props.busy}
              onClick={() => void openRecover()}
              class="inline-flex h-7 items-center gap-1.5 rounded-lg border border-accent/30 bg-accent-subtle px-2.5 text-2xs font-medium text-accent hover:border-accent/50 transition-colors cursor-pointer disabled:opacity-45 disabled:pointer-events-none"
              data-rc-tip="Verify your account to set a new vault password without losing any secrets"
            >
              <Iconify icon="iconoven:shield-check" size={12} class="shrink-0" />
              <span>Recover</span>
            </button>
            <button
              type="button"
              ref={press}
              data-secret-reset-trigger
              disabled={props.disabled || props.busy}
              onClick={openReset}
              class="inline-flex h-7 items-center gap-1.5 rounded-lg border border-border bg-surface px-2.5 text-2xs font-medium text-fg-secondary hover:border-danger/40 hover:bg-danger-subtle hover:text-danger transition-colors cursor-pointer disabled:opacity-45 disabled:pointer-events-none"
              data-rc-tip="Permanently delete the encrypted vault and clear all secrets"
            >
              <Iconify icon="iconoven:trash" size={12} class="shrink-0" />
              <span>Reset</span>
            </button>
          </div>
        </div>
      </Show>

      {/* Account Recovery Flow (preserves all stored secrets) */}
      <Show when={panel() === "recover"}>
        <div
          data-secret-recover-panel
          class="rounded-xl border border-border bg-surface p-3.5 space-y-3"
        >
          <div class="flex items-center justify-between gap-2">
            <div class="flex items-center gap-1.5 min-w-0">
              <Iconify icon="iconoven:shield-check" size={14} class="shrink-0 text-accent" />
              <span class="text-xs font-medium text-fg truncate">
                {recoveryKey() ? "Set a new vault password" : "Recover vault with your account"}
              </span>
            </div>
            <button
              type="button"
              ref={press}
              data-secret-recover-back
              onClick={closePanel}
              class="inline-flex h-6 items-center gap-1 rounded-md px-1.5 text-2xs text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
            >
              <Iconify icon="iconoven:arrow-left" size={11} />
              <span>Back</span>
            </button>
          </div>

          <Show when={recLoading()}>
            <div class="flex items-center justify-center gap-2 py-3 text-xs text-fg-muted">
              <Spinner class="w-3.5 h-3.5 text-accent" />
              <span>Checking account recovery…</span>
            </div>
          </Show>

          <Show when={!recLoading() && recStatus() && !recStatus()!.available}>
            <div class="space-y-2.5">
              <p class="text-2xs text-fg-secondary leading-relaxed">
                No gateway recovery key is stored for this vault yet (it may have been created offline). You can reset the vault to set a new password.
              </p>
              <div class="flex justify-end">
                <button
                  type="button"
                  ref={press}
                  onClick={openReset}
                  class="inline-flex h-7 items-center gap-1.5 rounded-lg border border-border bg-surface-subtle px-2.5 text-2xs font-medium text-fg-secondary hover:border-danger/40 hover:bg-danger-subtle hover:text-danger transition-colors cursor-pointer"
                >
                  <Iconify icon="iconoven:trash" size={12} />
                  <span>Reset vault instead</span>
                </button>
              </div>
            </div>
          </Show>

          {/* Step 1: Verify Gateway Account Login */}
          <Show when={!recLoading() && recStatus()?.available && !recoveryKey()}>
            <form onSubmit={(e) => void handleVerifyPasswordOrSso(e)} class="space-y-2.5">
              <p class="text-2xs text-fg-secondary leading-relaxed">
                Verify your account login to unlock recovery and keep all saved secrets intact.
              </p>

              <Show when={recStatus()?.methods?.password}>
                <div class="space-y-1">
                  <label
                    for="rc-secret-recover-acct-pw"
                    class="block text-2xs font-medium text-fg-secondary"
                  >
                    Account password
                  </label>
                  <div class="relative">
                    <input
                      id="rc-secret-recover-acct-pw"
                      type={showAcctPw() ? "text" : "password"}
                      autocomplete="current-password"
                      spellcheck={false}
                      disabled={verifying()}
                      value={acctPassword()}
                      onInput={(e) => {
                        setAcctPassword(e.currentTarget.value);
                        if (recError()) setRecError("");
                      }}
                      placeholder="Enter your Indirect account password"
                      data-secret-recover-acct-password
                      class="h-8 w-full rounded-lg border border-border-strong bg-surface pl-2.5 pr-8 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none disabled:opacity-50"
                    />
                    <button
                      type="button"
                      ref={press}
                      onClick={() => setShowAcctPw((v) => !v)}
                      class="absolute right-1 top-1/2 -translate-y-1/2 inline-flex h-6 w-6 items-center justify-center rounded-md text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                      aria-label={showAcctPw() ? "Hide account password" : "Show account password"}
                      data-rc-tip={showAcctPw() ? "Hide password" : "Show password"}
                    >
                      <Iconify icon={showAcctPw() ? "iconoven:eye-off" : "iconoven:eye"} size={13} />
                    </button>
                  </div>
                </div>
              </Show>

              <Show when={recStatus()?.methods?.totpRequired}>
                <div class="space-y-1">
                  <label
                    for="rc-secret-recover-totp"
                    class="block text-2xs font-medium text-fg-secondary"
                  >
                    2FA authenticator or recovery code
                  </label>
                  <input
                    id="rc-secret-recover-totp"
                    type="text"
                    inputmode="numeric"
                    autocomplete="one-time-code"
                    spellcheck={false}
                    disabled={verifying()}
                    value={totpCode()}
                    onInput={(e) => {
                      setTotpCode(e.currentTarget.value);
                      if (recError()) setRecError("");
                    }}
                    placeholder="6-digit code"
                    data-secret-recover-totp
                    class="h-8 w-full rounded-lg border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none disabled:opacity-50"
                  />
                </div>
              </Show>

              <Show when={recStatus()?.methods?.sso && recStatus()?.methods?.ssoFresh === false}>
                <div class="rounded-lg border border-warning/30 bg-warning-subtle px-2.5 py-1.5 text-2xs text-warning leading-relaxed">
                  Recent SSO sign-in required for vault recovery. Sign out and sign back in with SSO to verify your identity.
                </div>
              </Show>

              <Show when={recStatus()?.methods?.password || recStatus()?.methods?.sso}>
                <Button
                  type="submit"
                  variant="primary"
                  size="sm"
                  loading={verifying()}
                  disabled={
                    verifying() ||
                    (Boolean(recStatus()?.methods?.password) && !acctPassword()) ||
                    (!recStatus()?.methods?.password && recStatus()?.methods?.ssoFresh === false)
                  }
                  class="w-full justify-center"
                  data-secret-recover-verify
                >
                  {recStatus()?.methods?.password ? "Verify account password" : "Verify with SSO session"}
                </Button>
              </Show>

              <Show when={recStatus()?.methods?.google && recStatus()?.methods?.googleClientId}>
                <Show when={recStatus()?.methods?.password}>
                  <div class="flex items-center gap-2 text-2xs text-fg-muted">
                    <div class="h-px flex-1 bg-border-subtle" />
                    <span>or</span>
                    <div class="h-px flex-1 bg-border-subtle" />
                  </div>
                </Show>
                <div
                  ref={(el) => {
                    setGoogleBtnHost(el);
                    onCleanup(() => {
                      if (googleBtnHost() === el) setGoogleBtnHost(undefined);
                    });
                  }}
                  data-secret-recover-google
                  class="flex justify-center"
                />
              </Show>
            </form>
          </Show>

          {/* Step 2: Choose new vault password (all secrets preserved!) */}
          <Show when={Boolean(recoveryKey())}>
            <form onSubmit={(e) => void handleApplyRecovery(e)} class="space-y-2.5">
              <div class="flex items-center gap-1.5 rounded-lg border border-accent/25 bg-accent-subtle px-2.5 py-1.5 text-2xs text-accent">
                <Iconify icon="iconoven:check" size={12} class="shrink-0" />
                <span>Identity verified — all saved secrets will be preserved.</span>
              </div>

              <div class="space-y-1">
                <label
                  for="rc-secret-recover-new-pw"
                  class="block text-2xs font-medium text-fg-secondary"
                >
                  New vault password
                </label>
                <div class="relative">
                  <input
                    id="rc-secret-recover-new-pw"
                    type={showNewPw() ? "text" : "password"}
                    autocomplete="new-password"
                    spellcheck={false}
                    disabled={applyingRecovery()}
                    value={newVaultPw()}
                    onInput={(e) => {
                      setNewVaultPw(e.currentTarget.value);
                      if (recError()) setRecError("");
                    }}
                    placeholder={`At least ${MIN_VAULT_PASSWORD_LEN} characters`}
                    data-secret-recover-new-password
                    class="h-8 w-full rounded-lg border border-border-strong bg-surface pl-2.5 pr-8 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none disabled:opacity-50"
                  />
                  <button
                    type="button"
                    ref={press}
                    onClick={() => setShowNewPw((v) => !v)}
                    class="absolute right-1 top-1/2 -translate-y-1/2 inline-flex h-6 w-6 items-center justify-center rounded-md text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                    aria-label={showNewPw() ? "Hide password" : "Show password"}
                    data-rc-tip={showNewPw() ? "Hide password" : "Show password"}
                  >
                    <Iconify icon={showNewPw() ? "iconoven:eye-off" : "iconoven:eye"} size={13} />
                  </button>
                </div>
              </div>

              <div class="space-y-1">
                <label
                  for="rc-secret-recover-confirm-pw"
                  class="block text-2xs font-medium text-fg-secondary"
                >
                  Confirm new vault password
                </label>
                <input
                  id="rc-secret-recover-confirm-pw"
                  type={showNewPw() ? "text" : "password"}
                  autocomplete="new-password"
                  spellcheck={false}
                  disabled={applyingRecovery()}
                  value={confirmVaultPw()}
                  onInput={(e) => {
                    setConfirmVaultPw(e.currentTarget.value);
                    if (recError()) setRecError("");
                  }}
                  placeholder="Re-enter new vault password"
                  data-secret-recover-confirm-password
                  class="h-8 w-full rounded-lg border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none disabled:opacity-50"
                />
              </div>

              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={applyingRecovery()}
                disabled={!canApplyNewPw()}
                class="w-full justify-center"
                data-secret-recover-apply
              >
                Set new password & unlock
              </Button>
            </form>
          </Show>

          <Show when={newPwValidationError() || recError()}>
            <div
              role="alert"
              data-secret-recover-error
              class="flex items-start gap-1.5 text-2xs text-danger"
            >
              <Iconify icon="iconoven:alert-circle" size={13} class="mt-0.5 shrink-0" />
              <span>{newPwValidationError() || recError()}</span>
            </div>
          </Show>
        </div>
      </Show>

      {/* Destructive Reset Confirmation with 5-Second Mandatory Cooldown */}
      <Show when={panel() === "reset"}>
        <div
          data-secret-reset-confirm-panel
          class="rounded-xl border border-danger/30 bg-danger-subtle/35 p-3 space-y-2.5"
        >
          <div class="flex items-start gap-2">
            <Iconify icon="iconoven:alert-triangle" size={14} class="mt-0.5 shrink-0 text-danger" />
            <div class="min-w-0 space-y-0.5">
              <p class="text-xs font-medium text-fg">Clear all secrets and reset vault?</p>
              <p class="text-2xs text-fg-secondary leading-relaxed">
                This permanently erases the encrypted vault on this host and removes every saved secret. This cannot be undone.
              </p>
            </div>
          </div>

          <div
            class="h-1 w-full overflow-hidden rounded-full bg-surface-muted"
            aria-hidden="true"
          >
            <div
              class="h-full rounded-full bg-danger transition-[width] duration-1000 ease-linear"
              style={{ width: `${progressPct()}%` }}
            />
          </div>

          <div class="flex flex-wrap items-center justify-end gap-2">
            <button
              type="button"
              ref={press}
              data-secret-reset-keep
              disabled={props.busy}
              onClick={closePanel}
              class="inline-flex h-7 items-center rounded-lg border border-border bg-surface px-2.5 text-2xs font-medium text-fg-secondary hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer disabled:opacity-45"
            >
              Keep vault
            </button>
            <button
              type="button"
              ref={press}
              data-secret-reset-confirm
              disabled={remaining() > 0 || props.disabled || props.busy}
              onClick={() => void handleConfirmReset()}
              class="inline-flex h-7 items-center gap-1.5 rounded-lg bg-danger px-2.5 text-2xs font-medium text-white transition-opacity cursor-pointer hover:opacity-90 disabled:cursor-not-allowed disabled:opacity-55 tabular-nums"
            >
              <Iconify icon="iconoven:trash" size={12} class="shrink-0" />
              <span>
                {remaining() > 0
                  ? `Clear & reset (${remaining()}s)`
                  : props.busy
                    ? "Resetting…"
                    : "Clear all secrets & reset"}
              </span>
            </button>
          </div>
        </div>
      </Show>
    </div>
  );
}

/**
 * Unlock-on-use modal opened automatically when a user prompt or running tool
 * references `$[SECRET:NAME]$` while the host's encrypted vault is locked.
 *
 * - Unlocking (or recovering via gateway account login) resumes the held
 *   message / paused tool seamlessly.
 * - Cancelling stops the turn from starting or continuing.
 * - Resetting clears all stored secrets after the 5-second countdown safeguard
 *   and aborts the pending turn so placeholders are never sent unresolved.
 */
export function SecretVaultUnlockModal(props: {
  request: SecretVaultUnlockRequest | null;
  onUnlocked: () => void;
  onCancel: () => void;
  onResetComplete: () => void;
}) {
  const plugins = usePluginsCtx();
  const host = useHost();

  const [password, setPassword] = createSignal("");
  const [showPassword, setShowPassword] = createSignal(false);
  const [error, setError] = createSignal("");
  const [submitting, setSubmitting] = createSignal(false);

  let pwInputEl: HTMLInputElement | undefined;

  const isOpen = () => Boolean(props.request);
  const hostOnline = () => host.wsOpen() && host.activeHost()?.status === "online";

  createEffect(
    on(
      () => props.request,
      (req) => {
        setPassword("");
        setShowPassword(false);
        setError("");
        setSubmitting(false);
        if (req && typeof requestAnimationFrame === "function") {
          requestAnimationFrame(() => pwInputEl?.focus({ preventScroll: true }));
        }
      },
    ),
  );

  const visibleNames = createMemo(() => {
    const names = props.request?.secretNames ?? [];
    return names.slice(0, 6);
  });

  const extraCount = createMemo(() => {
    const total = props.request?.secretNames?.length ?? 0;
    return total > 6 ? total - 6 : 0;
  });

  async function handleSubmit(e: Event) {
    e.preventDefault();
    if (!props.request || submitting() || !hostOnline()) return;
    if (!password()) {
      setError("Enter your vault password.");
      return;
    }
    setSubmitting(true);
    setError("");
    const res = await plugins.unlockSecretsVault(password());
    setSubmitting(false);
    if (res.ok) {
      setPassword("");
      props.onUnlocked();
    } else {
      setError(res.error || "Incorrect vault password.");
      requestAnimationFrame(() => pwInputEl?.focus({ preventScroll: true }));
    }
  }

  async function handleReset() {
    if (!hostOnline() || submitting()) return;
    setSubmitting(true);
    setError("");
    const res = await plugins.resetSecretsVault();
    setSubmitting(false);
    if (res.ok) {
      setPassword("");
      props.onResetComplete();
    } else {
      setError(res.error || "Could not reset secrets vault.");
    }
  }

  const isToolRequest = () => props.request?.reason === "tool";

  return (
    <Dialog
      open={isOpen()}
      onClose={props.onCancel}
      title="Unlock secrets vault"
      width="max-w-md"
      chromeless
    >
      <div
        data-secret-unlock-modal
        class="relative overflow-hidden rounded-panel bg-surface"
      >
        <button
          type="button"
          ref={press}
          onClick={props.onCancel}
          aria-label="Cancel"
          data-rc-tip="Cancel"
          class="absolute right-3 top-3 inline-flex h-7 w-7 items-center justify-center rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
        >
          <Iconify icon="iconoven:close" size={15} />
        </button>

        <form onSubmit={(e) => void handleSubmit(e)}>
          <div class="px-5 pt-6 pb-4 text-center space-y-2.5 border-b border-border-subtle">
            <div class="flex justify-center">
              <InventoryIconTile icon="iconoven:lock" tone="amber" />
            </div>
            <div class="space-y-1">
              <h2 class="text-sm font-medium text-fg">Unlock secrets vault</h2>
              <p class="text-xs text-fg-secondary leading-relaxed">
                <Show
                  when={isToolRequest()}
                  fallback={
                    <>
                      Your message references a secret placeholder, but the vault on this host is locked.
                    </>
                  }
                >
                  <>
                    Tool{" "}
                    <code class="rounded bg-surface-muted px-1 py-0.5 font-mono text-2xs text-fg">
                      {props.request?.toolName || "tool"}
                    </code>{" "}
                    needs a secret placeholder, but the vault on this host is locked.
                  </>
                </Show>
              </p>
            </div>

            <Show when={visibleNames().length > 0}>
              <div class="flex flex-wrap items-center justify-center gap-1.5 pt-1">
                <For each={visibleNames()}>
                  {(name) => (
                    <code
                      data-secret-unlock-badge
                      class="rounded-md border border-border bg-surface-subtle px-1.5 py-0.5 font-mono text-2xs text-fg-secondary"
                    >
                      {formatSecretPlaceholder(name)}
                    </code>
                  )}
                </For>
                <Show when={extraCount() > 0}>
                  <span class="rounded-md border border-border-subtle bg-surface-subtle px-1.5 py-0.5 text-2xs text-fg-muted tabular-nums">
                    +{extraCount()} more
                  </span>
                </Show>
              </div>
            </Show>
          </div>

          <div class="px-5 py-4 space-y-3">
            <div class="space-y-1">
              <label
                for="rc-secret-modal-unlock-password"
                class="block text-xs font-medium text-fg-secondary"
              >
                Vault password
              </label>
              <div class="relative min-w-0">
                <input
                  id="rc-secret-modal-unlock-password"
                  ref={(el) => {
                    pwInputEl = el;
                  }}
                  type={showPassword() ? "text" : "password"}
                  autocomplete="current-password"
                  spellcheck={false}
                  disabled={!hostOnline() || submitting()}
                  value={password()}
                  onInput={(e) => {
                    setPassword(e.currentTarget.value);
                    if (error()) setError("");
                  }}
                  placeholder="Enter vault password"
                  data-secret-modal-password
                  class="h-8 w-full rounded-lg border border-border-strong bg-surface pl-2.5 pr-8 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none disabled:opacity-50"
                />
                <button
                  type="button"
                  ref={press}
                  onClick={() => setShowPassword((v) => !v)}
                  class="absolute right-1 top-1/2 -translate-y-1/2 inline-flex h-6 w-6 items-center justify-center rounded-md text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                  aria-label={showPassword() ? "Hide password" : "Show password"}
                  data-rc-tip={showPassword() ? "Hide password" : "Show password"}
                >
                  <Iconify icon={showPassword() ? "iconoven:eye-off" : "iconoven:eye"} size={13} />
                </button>
              </div>
            </div>

            <Show when={error()}>
              <div
                role="alert"
                data-secret-modal-error
                class="flex items-start gap-1.5 text-xs text-danger"
              >
                <Iconify icon="iconoven:alert-circle" size={13} class="mt-0.5 shrink-0" />
                <span>{error()}</span>
              </div>
            </Show>

            <div class="flex items-center justify-end gap-2 pt-0.5">
              <Button
                type="button"
                variant="secondary"
                size="sm"
                disabled={submitting()}
                onClick={props.onCancel}
                data-secret-modal-cancel
              >
                Cancel
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={submitting()}
                disabled={!hostOnline() || !password()}
                data-secret-modal-submit
              >
                {isToolRequest() ? "Unlock & continue" : "Unlock & send"}
              </Button>
            </div>
          </div>
        </form>

        <div class="border-t border-border-subtle bg-surface-subtle/40 px-5 py-3">
          <SecretVaultForgotControls
            disabled={!hostOnline()}
            busy={submitting() || plugins.secretsSaving()}
            hostId={host.activeHostId()}
            onRecovered={props.onUnlocked}
            onConfirmReset={handleReset}
          />
        </div>
      </div>
    </Dialog>
  );
}
