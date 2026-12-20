import { createEffect, createMemo, createSignal, createUniqueId, For, onCleanup, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Button } from "../../../ds/components/button";
import { pushLayer } from "../../../ds/primitives/layers";
import { Collapse } from "../../../ds/components/overlay";
import { press } from "../../../ds/motion/press";
import { SkillIcon } from "../SkillIcon";
import {
  DEFAULT_ADDON_SKILL_ICON,
  DEFAULT_BASE_SKILL_ICON,
  inspectSkillIcon,
  SKILL_ICON_CATALOG,
  SKILL_ICON_CATEGORIES,
  type SkillIconCategory,
} from "../../utils/skillIcons";
import { formatIconLabel } from "./pluginHelpers";

export interface SkillIconPickerProps {
  value: string;
  onChange: (next: string) => void;
  isBase?: boolean;
  disabled?: boolean;
}

export function SkillIconPicker(props: SkillIconPickerProps) {
  const pickerId = createUniqueId();
  const [open, setOpen] = createSignal(false);
  const [query, setQuery] = createSignal("");
  const [category, setCategory] = createSignal<"all" | SkillIconCategory>("all");

  let trigger!: HTMLButtonElement;
  let search: HTMLInputElement | undefined;
  let panel: HTMLDivElement | undefined;
  const close = () => {
    setOpen(false);
    trigger.focus({ preventScroll: true });
  };
  createEffect(() => {
    if (!open()) return;
    const frame = requestAnimationFrame(() => {
      search?.focus({ preventScroll: true });
      if (trigger.getBoundingClientRect().bottom > window.innerHeight / 2) {
        trigger.scrollIntoView({ block: "center", inline: "nearest" });
      }
    });
    const release = pushLayer({
      kind: "popover",
      contains: (node) => trigger.contains(node) || Boolean(panel?.contains(node)),
      onOutside: () => setOpen(false),
      onEscape: () => {
        if (query()) {
          setQuery("");
          search?.focus();
        } else close();
      },
    });
    onCleanup(() => {
      cancelAnimationFrame(frame);
      release();
    });
  });

  const inspected = createMemo(() => inspectSkillIcon(props.value, Boolean(props.isBase)));
  const isSearching = () => query().trim().length > 0;

  const filteredIcons = createMemo(() => {
    const q = query().trim().toLowerCase();
    const cat = category();
    return SKILL_ICON_CATALOG.filter((item) => {
      if (cat !== "all" && item.category !== cat) return false;
      if (!q) return true;
      return (
        item.label.toLowerCase().includes(q) ||
        item.id.toLowerCase().includes(q) ||
        item.keywords.some((kw) => kw.includes(q))
      );
    });
  });

  const defaultLabel = () =>
    formatIconLabel(props.isBase ? DEFAULT_BASE_SKILL_ICON : DEFAULT_ADDON_SKILL_ICON);

  const triggerLabel = () =>
    props.value.trim()
      ? formatIconLabel(inspected().normalized || props.value) || props.value.trim()
      : "Default";

  return (
    <div class="space-y-1.5">
      <div class="flex items-center gap-2">
        <button
          type="button"
          ref={(el) => { trigger = el; press(el); }}
          disabled={props.disabled}
          aria-expanded={open()}
          aria-label="Browse skill icons"
          data-selected-icon={inspected().normalized || ""}
          onClick={() => setOpen((v) => !v)}
          class="inline-flex h-8 items-center gap-2 rounded-control border border-border-strong bg-surface px-2.5 text-xs text-fg hover:bg-surface-subtle transition-colors cursor-pointer disabled:opacity-45 shrink-0"
        >
          <span class="inline-flex items-center justify-center text-accent shrink-0">
            <SkillIcon icon={props.value} isBase={props.isBase} size={14} />
          </span>
          <span class="truncate max-w-36 font-medium">{triggerLabel()}</span>
          <Iconify
            icon="iconoven:chevron-down"
            size={12}
            class={`text-fg-muted shrink-0 transition-transform duration-150 ${open() ? "rotate-180" : ""}`}
          />
        </button>

        <Show when={props.value.trim().length > 0}>
          <Button
            variant="secondary"
            size="xs"
            disabled={props.disabled}
            onClick={() => props.onChange("")}
            class="h-8 px-2.5"
            aria-label="Clear custom icon"
            data-rc-tip="Reset to default icon"
          >
            Clear
          </Button>
        </Show>
      </div>

      <Show when={props.value.trim().length > 0 && inspected().isFallback}>
        <p
          class={`flex items-center gap-1.5 text-2xs ${
            inspected().normalized ? "text-warning" : "text-danger"
          }`}
        >
          <Iconify icon="iconoven:alert-circle" size={12} class="shrink-0" />
          <span>
            {inspected().normalized
              ? `“${formatIconLabel(inspected().normalized) || inspected().normalized}” is unavailable offline. Using ${defaultLabel()}.`
              : "Invalid icon name. Enter a lowercase icon name such as rocket or shield-check."}
          </span>
        </p>
      </Show>

      <Collapse open={open()}>
        <div
          data-skill-icon-picker
          ref={panel}
          class="rounded-panel border border-border bg-surface-subtle p-2.5 space-y-2"
        >
          <div class="flex items-center gap-2 rounded-control border border-border bg-surface px-2.5 py-1.5 focus-within:border-accent transition-colors">
            <Iconify icon="iconoven:search" size={13} class="shrink-0 text-fg-muted" />
            <input
              ref={search}
              type="text"
              aria-label="Search bundled skill icons"
              value={query()}
              onInput={(e) => setQuery(e.currentTarget.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter" || e.key === "ArrowDown") {
                  e.preventDefault();
                  panel?.querySelector<HTMLButtonElement>("[data-icon-option]")?.focus();
                }
              }}
              placeholder="Search icons (hammer, shield, rocket, bug…)"
              class="min-w-0 flex-1 bg-transparent text-xs text-fg placeholder:text-fg-muted focus:outline-none"
            />
            <Show when={query().length > 0}>
              <button
                type="button"
                onClick={() => setQuery("")}
                class="ui-icon-button ui-icon-button-xs rounded"
                aria-label="Clear icon search"
              >
                <Iconify icon="iconoven:close" size={12} />
              </button>
            </Show>
          </div>

          <div class="flex items-center gap-1 flex-wrap" role="group" aria-label="Icon categories">
            <For each={SKILL_ICON_CATEGORIES}>
              {(cat) => {
                const active = () => category() === cat.id;
                return (
                  <button
                    type="button"
                    ref={press}
                    aria-pressed={active()}
                    onClick={() => setCategory(cat.id)}
                    disabled={props.disabled}
                    class={`rounded-md px-2 py-0.5 text-2xs font-medium transition-colors cursor-pointer ${
                      active() ? "bg-accent-subtle text-accent" : "text-fg-secondary hover:bg-surface-muted hover:text-fg"
                    }`}
                  >
                    {cat.label}
                  </button>
                );
              }}
            </For>
          </div>

          <Show
            when={filteredIcons().length > 0}
            fallback={
              <p class="py-2.5 text-center text-2xs text-fg-muted">
                No bundled icons match &ldquo;{query().trim()}&rdquo;.
              </p>
            }
          >
            <div
              class={`grid gap-1 max-h-40 min-h-0 overflow-y-auto overscroll-contain ${
                isSearching()
                  ? "grid-cols-[repeat(auto-fill,minmax(7.5rem,1fr))]"
                  : "grid-cols-[repeat(auto-fill,minmax(2.35rem,1fr))]"
              }`}
              onKeyDown={(e) => {
                if (!["ArrowRight", "ArrowLeft", "ArrowDown", "ArrowUp", "Home", "End"].includes(e.key)) return;
                const options = Array.from(e.currentTarget.querySelectorAll<HTMLButtonElement>("[data-icon-option]"));
                const index = options.indexOf(e.target as HTMLButtonElement);
                if (index < 0) return;
                const columns = getComputedStyle(e.currentTarget).gridTemplateColumns.split(" ").length;
                const delta = e.key === "ArrowRight" ? 1 : e.key === "ArrowLeft" ? -1 : e.key === "ArrowDown" ? columns : -columns;
                const next = e.key === "Home" ? 0 : e.key === "End" ? options.length - 1 : index + delta;
                e.preventDefault();
                options[next]?.focus();
              }}
            >
              <For each={filteredIcons()}>
                {(opt) => {
                  const active = () => inspected().normalized === opt.id;
                  const iconName = () => formatIconLabel(opt.id) || opt.label;
                  return (
                    <button
                      type="button"
                      ref={press}
                      disabled={props.disabled}
                      data-icon-option
                      tabIndex={opt === filteredIcons()[0] ? 0 : -1}
                      aria-pressed={active()}
                      aria-label={iconName()}
                      data-rc-tip={iconName()}
                      onClick={() => {
                        props.onChange(opt.id);
                        close();
                      }}
                      class={`flex h-9 w-full items-center rounded-lg transition-colors cursor-pointer ${
                        isSearching() ? "justify-start gap-2 px-2.5 text-left" : "justify-center"
                      } ${
                        active() ? "bg-accent-subtle text-accent" : "text-fg-secondary hover:bg-surface-muted hover:text-fg"
                      }`}
                    >
                      <Iconify icon={opt.id} size={16} class="shrink-0" />
                      <Show when={isSearching()}>
                        <span class="truncate text-2xs">{iconName()}</span>
                      </Show>
                    </button>
                  );
                }}
              </For>
            </div>
          </Show>

          {/* Manual icon name entry with aligned label above input */}
          <div class="space-y-1 border-t border-border-subtle pt-2">
            <label for={`${pickerId}-custom`} class="block text-xs font-medium text-fg">
              Custom icon
            </label>
            <input
              id={`${pickerId}-custom`}
              type="text"
              aria-label="Custom icon identifier"
              disabled={props.disabled}
              value={props.value}
              onInput={(e) => props.onChange(e.currentTarget.value)}
              placeholder={`Icon name (default: ${defaultLabel().toLowerCase()})`}
              class="h-8 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none disabled:opacity-45"
            />
          </div>
        </div>
      </Collapse>
    </div>
  );
}
