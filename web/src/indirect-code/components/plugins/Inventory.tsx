import { Show, type JSX } from "solid-js";
import { Icon } from "../../../components/icon";
import type { BadgeTone } from "../../../ds/components/controls";

/** Keep newly inserted diagnostics above the sticky form actions. */
export function revealFormResult(el: HTMLElement) {
  requestAnimationFrame(() => {
    if (el.isConnected) el.scrollIntoView({ block: "nearest", inline: "nearest" });
  });
}

export function InventorySearch(props: {
  label: string;
  placeholder: string;
  clearLabel: string;
  value: string;
  onChange: (value: string) => void;
  children: JSX.Element;
}) {
  let input!: HTMLInputElement;
  const clear = () => {
    props.onChange("");
    input.focus({ preventScroll: true });
  };
  return (
    <div class="rc-inventory-search flex flex-wrap items-center gap-x-4 gap-y-2.5">
      <div class="flex min-w-0 flex-[1_1_16rem] items-center gap-2 rounded-control bg-surface-subtle px-3 border border-border-subtle focus-within:border-accent transition-colors">
        <Icon icon="lucide:search" size={14} class="shrink-0 text-fg-muted" />
        <input
          ref={input}
          type="text"
          aria-label={props.label}
          placeholder={props.placeholder}
          value={props.value}
          onInput={(e) => props.onChange(e.currentTarget.value)}
          onKeyDown={(e) => {
            if (e.key !== "Escape" || !props.value || e.isComposing) return;
            e.preventDefault();
            e.stopPropagation();
            clear();
          }}
          class="h-9 min-w-0 flex-1 bg-transparent text-xs text-fg placeholder:text-fg-muted focus:outline-none"
        />
        <Show when={props.value}>
          <button type="button" onClick={clear} class="ui-icon-button ui-icon-button-xs -mr-1.5" aria-label={props.clearLabel} data-rc-tip="Clear search">
            <Icon icon="lucide:x" size={13} />
          </button>
        </Show>
      </div>
      <div class="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-2">{props.children}</div>
    </div>
  );
}

/** Status stays readable without introducing a second control shape. */
export function InventoryStatus(props: { tone: BadgeTone; children: JSX.Element }) {
  return (
    <span class="rc-inventory-status inline-flex items-center gap-1.5 text-2xs whitespace-nowrap" data-tone={props.tone}>
      <span class="size-1.5 rounded-full bg-current" aria-hidden="true" />
      {props.children}
    </span>
  );
}
