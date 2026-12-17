import { createEffect, createMemo, createSignal, Index, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { InventoryStatus } from "./Inventory";
import { Button } from "../../../ds/components/button";
import { press } from "../../../ds/motion/press";
import { safeHttpsUrl } from "../../hooks/usePlugins";
import type { PluginVariableSpec } from "../../types";

export interface PluginVariablesFormProps {
  identity: string;
  variables: PluginVariableSpec[];
  hostOnline: () => boolean;
  autoDisabledForSetup?: boolean;
  submitEnableLabel?: string;
  highlight?: boolean;
  onSave: (
    updates: Record<string, string | null>,
    enableAfter: boolean,
  ) => Promise<boolean>;
}

export function PluginVariablesForm(props: PluginVariablesFormProps) {
  const [drafts, setDrafts] = createSignal<Record<string, string>>({});
  const [replacing, setReplacing] = createSignal<Record<string, boolean>>({});
  const [cleared, setCleared] = createSignal<Record<string, boolean>>({});
  const [revealed, setRevealed] = createSignal<Record<string, boolean>>({});
  const [saving, setSaving] = createSignal(false);

  const resetDrafts = () => {
    setDrafts({});
    setReplacing({});
    setCleared({});
    setRevealed({});
  };

  // Detail pulls create fresh objects even when the form hasn't changed.
  const schema = createMemo(() =>
    JSON.stringify([props.identity, props.variables.map((v) => [v.name, v.configured])]),
  );
  createEffect(() => {
    schema();
    resetDrafts();
  });

  const hasChanges = createMemo(() => {
    const d = drafts();
    const cl = cleared();
    for (const v of props.variables) {
      if (cl[v.name]) return true;
      if (typeof d[v.name] === "string" && d[v.name]!.trim().length > 0) return true;
    }
    return false;
  });

  const anyEditing = createMemo(() => {
    const rep = replacing();
    const cl = cleared();
    return props.variables.some((v) => !v.configured || Boolean(rep[v.name]) || Boolean(cl[v.name]));
  });

  const allSatisfiedAfterSave = createMemo(() => {
    const d = drafts();
    const cl = cleared();
    return props.variables.every((v) => {
      if (cl[v.name]) return false;
      if (typeof d[v.name] === "string" && d[v.name]!.trim().length > 0) return true;
      return v.configured;
    });
  });

  const needsSetup = createMemo(
    () => Boolean(props.autoDisabledForSetup) || props.variables.some((v) => !v.configured),
  );

  const handleSubmit = async (e: Event) => {
    e.preventDefault();
    if (!props.hostOnline() || saving() || !hasChanges()) return;
    const updates: Record<string, string | null> = {};
    const d = drafts();
    const cl = cleared();
    for (const v of props.variables) {
      if (cl[v.name]) {
        updates[v.name] = null;
      } else if (typeof d[v.name] === "string" && d[v.name]!.trim().length > 0) {
        updates[v.name] = d[v.name]!.trim();
      }
    }
    if (Object.keys(updates).length === 0) return;
    setSaving(true);
    try {
      const enableAfter = Boolean(props.autoDisabledForSetup && allSatisfiedAfterSave());
      const target = props.identity;
      if ((await props.onSave(updates, enableAfter)) && target === props.identity) resetDrafts();
    } finally {
      setSaving(false);
    }
  };

  return (
    <form
      onSubmit={(e) => void handleSubmit(e)}
      class={`rc-inventory-form rounded-xl border bg-surface overflow-hidden ${
        needsSetup() ? "border-warning/40" : "border-border"
      }`}
    >
      <div class="flex items-center justify-between gap-2 border-b border-border-subtle bg-surface-subtle/60 px-3.5 py-2">
        <div class="flex items-center gap-2 min-w-0">
          <h4 class="text-xs font-medium text-fg">Variables</h4>
          <Show when={needsSetup()}>
            <InventoryStatus tone="warning">Setup required</InventoryStatus>
          </Show>
        </div>
        <span
          class="text-2xs text-fg-muted truncate"
          data-rc-tip="Stored in the host secret vault (0600) and never returned to the browser."
        >
          Stored on host
        </span>
      </div>

      <div class="divide-y divide-border-subtle px-3.5">
        <Index each={props.variables}>
          {(v) => {
            const isConfigured = () => v().configured && !cleared()[v().name];
            const isEditing = () => !isConfigured() || Boolean(replacing()[v().name]);
            const isRevealed = () => Boolean(revealed()[v().name]);
            const extLink = () => safeHttpsUrl(v().link);

            return (
              <div class="py-2.5 space-y-2">
                <div class="flex items-center justify-between gap-2 flex-wrap">
                  <div class="flex items-center gap-1.5 min-w-0 flex-wrap">
                    <span class="text-xs font-medium text-fg">
                      {v().title || v().name}
                    </span>
                    <code class="font-mono text-2xs text-fg-muted [overflow-wrap:anywhere]">
                      {`\${${v().name}}`}
                    </code>
                    <Show when={!isConfigured()}>
                      <InventoryStatus tone="warning">Required</InventoryStatus>
                    </Show>
                  </div>
                  <Show
                    when={isEditing()}
                    fallback={
                      <div class="flex items-center gap-2.5 shrink-0 text-2xs">
                        <span class="inline-flex items-center gap-1 text-fg-muted">
                          <Iconify icon="lucide:lock" size={11} class="text-success shrink-0" />
                          <span>Configured</span>
                        </span>
                        <button
                          type="button"
                          ref={press}
                          disabled={!props.hostOnline() || saving()}
                          onClick={() =>
                            setReplacing((prev) => ({ ...prev, [v().name]: true }))
                          }
                          class="text-accent hover:underline font-medium cursor-pointer disabled:opacity-45"
                        >
                          Replace
                        </button>
                        <button
                          type="button"
                          ref={press}
                          disabled={!props.hostOnline() || saving()}
                          onClick={() => {
                            setReplacing((prev) => ({ ...prev, [v().name]: true }));
                            setCleared((prev) => ({ ...prev, [v().name]: true }));
                          }}
                          class="text-fg-muted hover:text-danger font-medium cursor-pointer disabled:opacity-45"
                        >
                          Clear
                        </button>
                      </div>
                    }
                  >
                    <Show when={extLink()}>
                      {(href) => (
                        <a
                          href={href()}
                          target="_blank"
                          rel="noopener noreferrer"
                          class="inline-flex items-center gap-1 text-2xs font-medium text-accent hover:underline shrink-0"
                        >
                          <span>Get value</span>
                          <Iconify icon="lucide:external-link" size={11} />
                        </a>
                      )}
                    </Show>
                  </Show>
                </div>

                <Show when={v().description && isEditing()}>
                  <p class="text-2xs text-fg-muted leading-snug">{v().description}</p>
                </Show>

                <Show when={isEditing()}>
                  <div class="flex items-center gap-1.5">
                    <input
                      type={isRevealed() ? "text" : "password"}
                      autocomplete="off"
                      disabled={!props.hostOnline() || saving()}
                      aria-label={v().title || v().name}
                      value={drafts()[v().name] ?? ""}
                      onInput={(e) => {
                        const val = e.currentTarget.value;
                        setDrafts((prev) => ({ ...prev, [v().name]: val }));
                        if (cleared()[v().name] && val.length > 0) {
                          setCleared((prev) => ({ ...prev, [v().name]: false }));
                        }
                      }}
                      placeholder={
                        v().configured
                          ? "Enter replacement value…"
                          : `Enter ${v().title || v().name}…`
                      }
                      class="h-8 min-w-0 flex-1 rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none disabled:opacity-50"
                    />
                    <button
                      type="button"
                      ref={press}
                      onClick={() =>
                        setRevealed((prev) => ({ ...prev, [v().name]: !prev[v().name] }))
                      }
                      class="ui-icon-button h-8 w-8 text-fg-muted hover:text-fg"
                      aria-label={isRevealed() ? "Hide secret value" : "Reveal secret value"}
                    >
                      <Show
                        when={isRevealed()}
                        fallback={<Iconify icon="lucide:eye" size={13} />}
                      >
                        <Iconify icon="lucide:eye-off" size={13} />
                      </Show>
                    </button>
                    <Show when={v().configured && (replacing()[v().name] || cleared()[v().name])}>
                      <button
                        type="button"
                        ref={press}
                        disabled={saving()}
                        onClick={() => {
                          setRevealed((prev) => ({ ...prev, [v().name]: false }));
                          setReplacing((prev) => ({ ...prev, [v().name]: false }));
                          setCleared((prev) => ({ ...prev, [v().name]: false }));
                          setDrafts((prev) => {
                            const next = { ...prev };
                            delete next[v().name];
                            return next;
                          });
                        }}
                        class="px-2 py-1 text-2xs font-medium text-fg-muted hover:text-fg cursor-pointer"
                      >
                        Cancel
                      </button>
                    </Show>
                  </div>
                </Show>
              </div>
            );
          }}
        </Index>
      </div>

      {/* Show save bar ONLY when an input is open or edits are pending */}
      <Show when={anyEditing() || hasChanges()}>
        <div class="flex items-center justify-end gap-2 border-t border-border-subtle bg-surface-subtle/40 px-3.5 py-2">
          <Button
            type="submit"
            variant="primary"
            size="xs"
            loading={saving()}
            disabled={!props.hostOnline() || !hasChanges()}
          >
            {props.autoDisabledForSetup && allSatisfiedAfterSave()
              ? (props.submitEnableLabel ?? "Save & enable plugin")
              : "Save variables"}
          </Button>
        </div>
      </Show>
    </form>
  );
}
