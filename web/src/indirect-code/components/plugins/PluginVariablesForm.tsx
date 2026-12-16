import { createEffect, createMemo, createSignal, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Badge } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { press } from "../../../ds/motion/press";
import { safeHttpsUrl } from "../../hooks/usePlugins";
import type { PluginVariableSpec } from "../../types";

export interface PluginVariablesFormProps {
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

  // Reset edit state when variable list changes after a save/reload.
  createEffect(() => {
    void props.variables.map((v) => `${v.name}:${v.configured}`).join(",");
    setDrafts({});
    setReplacing({});
    setCleared({});
    setRevealed({});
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

  const allSatisfiedAfterSave = createMemo(() => {
    const d = drafts();
    const cl = cleared();
    return props.variables.every((v) => {
      if (cl[v.name]) return false;
      if (typeof d[v.name] === "string" && d[v.name]!.trim().length > 0) return true;
      return v.configured;
    });
  });

  const handleSubmit = async (e: Event) => {
    e.preventDefault();
    if (saving() || !hasChanges()) return;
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
      await props.onSave(updates, enableAfter);
    } finally {
      setSaving(false);
    }
  };

  return (
    <form
      onSubmit={(e) => void handleSubmit(e)}
      class={`rounded-panel border p-3.5 space-y-3 ${
        props.highlight
          ? "border-warning/40 bg-warning-subtle/30"
          : "border-border bg-surface"
      }`}
    >
      <div class="flex items-start justify-between gap-2">
        <div class="min-w-0">
          <h4 class="text-xs font-medium text-fg">Variables setup</h4>
          <p class="mt-0.5 text-2xs text-fg-muted leading-relaxed">
            Values are stored in the host secret vault (0600) and never sent back to the browser.
          </p>
        </div>
        <Show when={props.autoDisabledForSetup}>
          <Badge dot size="sm" tone="warning">
            Setup required
          </Badge>
        </Show>
      </div>

      <div class="space-y-2.5">
        <For each={props.variables}>
          {(v) => {
            const isConfigured = () => v.configured && !cleared()[v.name];
            const isEditing = () => !isConfigured() || Boolean(replacing()[v.name]);
            const isRevealed = () => Boolean(revealed()[v.name]);
            const extLink = () => safeHttpsUrl(v.link);

            return (
              <div class="rounded-lg border border-border bg-surface p-2.5 space-y-1.5">
                <div class="flex items-center justify-between gap-2 flex-wrap">
                  <div class="flex items-center gap-1.5 min-w-0 flex-wrap">
                    <span class="text-xs font-medium text-fg">
                      {v.title || v.name}
                    </span>
                    <code class="rounded-inner border border-border bg-surface-subtle px-1.5 py-px font-mono text-2xs text-fg-muted">
                      {`\${${v.name}}`}
                    </code>
                    <Badge
                      dot
                      size="sm"
                      tone={isConfigured() ? "success" : "warning"}
                    >
                      {isConfigured() ? "Configured" : "Required"}
                    </Badge>
                  </div>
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
                </div>

                <Show when={v.description}>
                  <p class="text-2xs text-fg-muted leading-snug">{v.description}</p>
                </Show>

                <Show
                  when={isEditing()}
                  fallback={
                    <div class="flex items-center justify-between gap-2 rounded-control border border-border bg-surface-subtle px-2.5 py-1.5 text-2xs">
                      <span class="inline-flex items-center gap-1.5 text-fg-secondary">
                        <Iconify icon="lucide:lock" size={12} class="text-success shrink-0" />
                        <span>Configured (hidden)</span>
                      </span>
                      <div class="flex items-center gap-2 shrink-0">
                        <button
                          type="button"
                          ref={press}
                          disabled={!props.hostOnline() || saving()}
                          onClick={() =>
                            setReplacing((prev) => ({ ...prev, [v.name]: true }))
                          }
                          class="text-accent hover:underline font-medium cursor-pointer disabled:opacity-45"
                        >
                          Replace
                        </button>
                        <button
                          type="button"
                          ref={press}
                          disabled={!props.hostOnline() || saving()}
                          onClick={() =>
                            setCleared((prev) => ({ ...prev, [v.name]: true }))
                          }
                          class="text-fg-muted hover:text-danger font-medium cursor-pointer disabled:opacity-45"
                        >
                          Clear
                        </button>
                      </div>
                    </div>
                  }
                >
                  <div class="flex items-center gap-1.5">
                    <input
                      type={isRevealed() ? "text" : "password"}
                      autocomplete="off"
                      disabled={!props.hostOnline() || saving()}
                      aria-label={v.title || v.name}
                      value={drafts()[v.name] ?? ""}
                      onInput={(e) => {
                        const val = e.currentTarget.value;
                        setDrafts((prev) => ({ ...prev, [v.name]: val }));
                        if (cleared()[v.name] && val.length > 0) {
                          setCleared((prev) => ({ ...prev, [v.name]: false }));
                        }
                      }}
                      placeholder={v.configured ? "Enter replacement value…" : `Enter ${v.title || v.name}…`}
                      class="h-8 min-w-0 flex-1 rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none disabled:opacity-50"
                    />
                    <button
                      type="button"
                      ref={press}
                      onClick={() =>
                        setRevealed((prev) => ({ ...prev, [v.name]: !prev[v.name] }))
                      }
                      class="ui-icon-button h-8 w-8 rounded-control border border-border bg-surface text-fg-muted hover:text-fg"
                      aria-label={isRevealed() ? "Hide secret value" : "Reveal secret value"}
                    >
                      <Show
                        when={isRevealed()}
                        fallback={<Iconify icon="lucide:eye" size={13} />}
                      >
                        <Iconify icon="lucide:eye-off" size={13} />
                      </Show>
                    </button>
                    <Show when={v.configured && (replacing()[v.name] || cleared()[v.name])}>
                      <button
                        type="button"
                        ref={press}
                        onClick={() => {
                          setReplacing((prev) => ({ ...prev, [v.name]: false }));
                          setCleared((prev) => ({ ...prev, [v.name]: false }));
                          setDrafts((prev) => {
                            const next = { ...prev };
                            delete next[v.name];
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
        </For>
      </div>

      <div class="flex items-center justify-end gap-2 pt-0.5">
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
    </form>
  );
}
