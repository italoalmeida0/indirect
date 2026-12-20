import { children, createMemo, createSignal, onCleanup, Show, type JSX } from "solid-js";
import { Icon } from "../../../components/icon";
import type { BadgeTone } from "../../../ds/components/controls";
import { Menu } from "../../../ds/components/menu";
import { animate } from "../../../ds/motion/animate";
import { press } from "../../../ds/motion/press";
import { motionTokens } from "../../../ds/motion/tokens";

/** Uniform symmetric middle-dot separator for metadata rows (pair with gap-1.5). */
export function MetaDot(props: { class?: string }) {
  return (
    <span
      aria-hidden="true"
      class={`shrink-0 select-none text-fg-muted/60 ${props.class ?? ""}`}
    >
      ·
    </span>
  );
}

/** Keep newly inserted diagnostics above the sticky form actions. */
export function revealFormResult(el: HTMLElement) {
  requestAnimationFrame(() => {
    if (el.isConnected) el.scrollIntoView({ block: "nearest", inline: "nearest" });
  });
}

function hasResolvedContent(resolved: JSX.Element): boolean {
  if (resolved == null || resolved === false || resolved === "") return false;
  if (Array.isArray(resolved)) {
    return resolved.some((item) => item != null && item !== false && item !== "");
  }
  return true;
}

export function InventorySearch(props: {
  label: string;
  placeholder: string;
  clearLabel: string;
  value: string;
  onChange: (value: string) => void;
  children?: JSX.Element;
  chips?: JSX.Element;
}) {
  let input!: HTMLInputElement;
  const resolvedChildren = children(() => props.children);
  const resolvedChips = children(() => props.chips);
  const hasChildren = createMemo(() => hasResolvedContent(resolvedChildren()));
  const hasChips = createMemo(() => hasResolvedContent(resolvedChips()));
  const clear = () => {
    props.onChange("");
    input.focus({ preventScroll: true });
  };
  return (
    <div class="space-y-2">
      <div class="rc-inventory-search flex flex-wrap items-center gap-2">
        <div class="rc-inventory-input flex min-w-0 flex-[1_1_13rem] items-center gap-2 rounded-lg border border-border bg-surface px-2.5 focus-within:border-accent transition-colors">
          <Icon icon="iconoven:search" size={13} class="shrink-0 text-fg-muted" />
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
            class="h-8 min-w-0 flex-1 bg-transparent text-xs text-fg placeholder:text-fg-muted focus:outline-none"
          />
          <Show when={props.value}>
            <button
              type="button"
              onClick={clear}
              class="ui-icon-button ui-icon-button-xs -mr-1 text-fg-muted hover:text-fg"
              aria-label={props.clearLabel}
              data-rc-tip="Clear search"
            >
              <Icon icon="iconoven:close" size={12} />
            </button>
          </Show>
        </div>
        <Show when={hasChildren()}>
          <div class="rc-inventory-search-controls flex min-w-0 shrink-0 flex-wrap items-center gap-2">
            {resolvedChildren()}
          </div>
        </Show>
      </div>
      <Show when={hasChips()}>
        <div class="flex flex-wrap items-center gap-1.5">{resolvedChips()}</div>
      </Show>
    </div>
  );
}

/** Quiet filter popover trigger built on the DS Menu primitive. */
export function FilterMenuButton(props: {
  label: string;
  activeCount?: number;
  children: JSX.Element;
}) {
  const [open, setOpen] = createSignal(false);
  let anchorEl: HTMLButtonElement | undefined;
  const active = () => (props.activeCount ?? 0) > 0;

  return (
    <>
      <button
        type="button"
        ref={(el) => {
          anchorEl = el;
          press(el);
        }}
        aria-haspopup="menu"
        aria-expanded={open()}
        aria-label={props.label}
        data-active={active() ? "true" : undefined}
        onClick={() => setOpen((v) => !v)}
        class={`rc-filter-btn inline-flex h-8 shrink-0 items-center gap-1.5 rounded-lg border px-2.5 text-xs font-medium transition-colors cursor-pointer ${
          active()
            ? "border-accent/40 bg-accent-subtle text-accent"
            : "border-border bg-surface text-fg-secondary hover:bg-surface-muted hover:text-fg"
        }`}
      >
        <Icon icon="iconoven:filter" size={13} class="shrink-0" />
        <span>Filter</span>
        <Show when={active()}>
          <span class="tabular-nums text-2xs">{props.activeCount}</span>
        </Show>
      </button>
      <Menu
        open={open()}
        onClose={() => setOpen(false)}
        anchor={() => anchorEl}
        placement="bottom-end"
        label={props.label}
      >
        {props.children}
      </Menu>
    </>
  );
}

/** Subtle removable active filter pill shown only when a non-default filter is set. */
export function ActiveFilterChip(props: {
  label: string;
  onRemove: () => void;
}) {
  return (
    <span class="inline-flex items-center gap-1 rounded-pill border border-border bg-surface-subtle pl-2.5 pr-1 py-0.5 text-2xs text-fg-secondary">
      <span>{props.label}</span>
      <button
        type="button"
        onClick={props.onRemove}
        aria-label={`Remove ${props.label} filter`}
        class="inline-flex size-4 items-center justify-center rounded-full text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
      >
        <Icon icon="iconoven:close" size={11} />
      </button>
    </span>
  );
}

export type IconTileTone =
  | "neutral"
  | "accent"
  | "sky"
  | "violet"
  | "amber"
  | "green"
  | "danger"
  | "muted";

/** Uniform 32px squircle medallion shared across Plugins, MCP, Skills & Drawer headers. */
export function InventoryIconTile(props: {
  tone?: IconTileTone;
  size?: "sm" | "md";
  logoUrl?: string;
  icon?: string;
  iconSize?: number;
  class?: string;
  children?: JSX.Element;
}) {
  const dim = () => (props.size === "sm" ? "rc-icon-tile-sm" : "");
  const glyphSize = () => props.iconSize ?? (props.size === "sm" ? 13 : 15);
  const resolvedChildren = children(() => props.children);
  const hasChildren = createMemo(() => hasResolvedContent(resolvedChildren()));
  return (
    <span
      class={`rc-icon-tile ${dim()} ${props.logoUrl ? "p-1" : ""} ${props.class ?? ""}`}
      data-tone={
        props.logoUrl
          ? undefined
          : props.tone && props.tone !== "neutral"
            ? props.tone
            : undefined
      }
      aria-hidden="true"
    >
      <Show
        when={props.logoUrl}
        fallback={
          <Show
            when={hasChildren()}
            fallback={<Icon icon={props.icon ?? "iconoven:puzzle"} size={glyphSize()} />}
          >
            {resolvedChildren()}
          </Show>
        }
      >
        {(url) => <img src={url()} alt="" class="h-full w-full object-contain" />}
      </Show>
    </span>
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

/** Micro-tinted glass exception pill — optionally clickable to jump straight to recovery. */
export function InventoryStatusPill(props: {
  tone: BadgeTone;
  onClick?: (e: MouseEvent) => void;
  tip?: string;
  children: JSX.Element;
}) {
  return (
    <Show
      when={props.onClick}
      fallback={
        <span class="rc-status-pill" data-tone={props.tone} data-rc-tip={props.tip}>
          <span class="size-1.5 shrink-0 rounded-full bg-current" aria-hidden="true" />
          <span>{props.children}</span>
        </span>
      }
    >
      {(handler) => (
        <button
          type="button"
          onClick={(e) => handler()(e)}
          class="rc-status-pill"
          data-tone={props.tone}
          data-rc-tip={props.tip}
        >
          <span class="size-1.5 shrink-0 rounded-full bg-current" aria-hidden="true" />
          <span>{props.children}</span>
        </button>
      )}
    </Show>
  );
}

/** Quiet 6px emerald beacon with a soft radial halo for healthy connected MCP servers. */
export function ConnectedBeacon(props: { label?: string; tip?: string }) {
  return (
    <span
      class="inline-flex items-center gap-1.5 pl-0.5 text-2xs font-medium leading-tight text-success whitespace-nowrap"
      data-rc-tip={props.tip}
    >
      <span class="rc-status-beacon" aria-hidden="true" />
      <span>{props.label ?? "Connected"}</span>
    </span>
  );
}

/**
 * Icon-only destructive trigger (trash-2) that morphs into an inline confirmation
 * without breaking the vertical icon rail alignment on list rows.
 */
export function RowConfirmDelete(props: {
  ariaLabel: string;
  tip?: string;
  question: string;
  confirmLabel?: string;
  disabled?: boolean;
  onConfirm: () => Promise<unknown> | unknown;
}) {
  const [phase, setPhase] = createSignal<"idle" | "confirm" | "busy" | "done" | "error">("idle");
  let root: HTMLSpanElement | undefined;
  let transitioning = false;
  let resetTimer: number | undefined;

  onCleanup(() => {
    if (resetTimer !== undefined) window.clearTimeout(resetTimer);
  });

  const morph = () => {
    if (!root) return;
    const from = root.getBoundingClientRect().width;
    queueMicrotask(() => {
      if (!root) return;
      const to = root.scrollWidth;
      animate(root, { width: `${to}px` }, motionTokens.spring.morph, {
        from: { width: `${from}px` },
        clear: ["width"],
      });
    });
  };

  const go = (next: ReturnType<typeof phase>) => {
    morph();
    transitioning = next === "confirm";
    setPhase(next);
  };

  const confirm = async () => {
    go("busy");
    try {
      await props.onConfirm();
      go("done");
      resetTimer = window.setTimeout(() => go("idle"), 1400);
    } catch {
      go("error");
      resetTimer = window.setTimeout(() => go("idle"), 2000);
    }
  };

  return (
    <span
      ref={root}
      data-confirm-phase={phase()}
      class="inline-flex items-center gap-1.5 overflow-hidden whitespace-nowrap"
      onKeyDown={(event) => {
        if (event.key === "Escape" && phase() === "confirm") {
          event.stopPropagation();
          go("idle");
        }
      }}
      onFocusOut={(event) => {
        if (transitioning || phase() !== "confirm") return;
        const related = event.relatedTarget as Node | null;
        if (related && root?.contains(related)) return;
        queueMicrotask(() => {
          if (transitioning || phase() !== "confirm") return;
          if (!root?.contains(document.activeElement)) go("idle");
        });
      }}
    >
      <Show when={phase() === "idle"}>
        <button
          type="button"
          ref={press}
          disabled={props.disabled}
          onClick={() => go("confirm")}
          class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-danger-subtle hover:text-danger disabled:opacity-45"
          aria-label={props.ariaLabel}
          data-rc-tip={props.tip ?? props.ariaLabel}
        >
          <Icon icon="iconoven:trash" size={13} />
        </button>
      </Show>
      <Show when={phase() === "confirm"}>
        <span class="text-xs text-fg-secondary px-1">{props.question}</span>
        <button
          type="button"
          ref={press}
          class="ui-button ui-button-ghost ui-button-xs"
          onClick={() => go("idle")}
        >
          <span class="ui-button-label">Cancel</span>
        </button>
        <button
          type="button"
          ref={(el) => {
            press(el);
            queueMicrotask(() => {
              if (phase() === "confirm") el.focus({ preventScroll: true });
              transitioning = false;
            });
          }}
          class="ui-button ui-button-danger-solid ui-button-xs"
          onClick={() => void confirm()}
        >
          <span class="ui-button-label">{props.confirmLabel ?? "Remove"}</span>
        </button>
      </Show>
      <Show when={phase() === "busy"}>
        <span class="ui-button ui-button-secondary ui-button-xs" aria-busy="true" role="status" aria-label="Working">
          <span class="ui-spinner" />
        </span>
      </Show>
      <Show when={phase() === "done" || phase() === "error"}>
        <span class={`text-xs px-1.5 ${phase() === "done" ? "text-success" : "text-danger"}`} role="status">
          {phase() === "done" ? "Done" : "Failed"}
        </span>
      </Show>
    </span>
  );
}

/**
 * Destructive confirm button with leading icon (e.g. Trash2) scoped strictly to
 * Plugins/MCP/Skills drawers & broken-file rows (never mutates global DS ConfirmButton).
 */
export function InventoryConfirmButton(props: {
  label: string;
  icon?: string;
  question: string;
  confirmLabel?: string;
  size?: "xs" | "sm";
  disabled?: boolean;
  class?: string;
  onConfirm: () => Promise<unknown> | unknown;
}) {
  const [phase, setPhase] = createSignal<"idle" | "confirm" | "busy" | "done" | "error">("idle");
  let root: HTMLSpanElement | undefined;
  let transitioning = false;
  let resetTimer: number | undefined;

  onCleanup(() => {
    if (resetTimer !== undefined) window.clearTimeout(resetTimer);
  });

  const morph = () => {
    if (!root) return;
    const from = root.getBoundingClientRect().width;
    queueMicrotask(() => {
      if (!root) return;
      const to = root.scrollWidth;
      animate(root, { width: `${to}px` }, motionTokens.spring.morph, {
        from: { width: `${from}px` },
        clear: ["width"],
      });
    });
  };

  const go = (next: ReturnType<typeof phase>) => {
    morph();
    transitioning = next === "confirm";
    setPhase(next);
  };

  const confirm = async () => {
    go("busy");
    try {
      await props.onConfirm();
      go("done");
      resetTimer = window.setTimeout(() => go("idle"), 1400);
    } catch {
      go("error");
      resetTimer = window.setTimeout(() => go("idle"), 2000);
    }
  };

  const size = () => props.size ?? "xs";

  return (
    <span
      ref={root}
      data-confirm-phase={phase()}
      class={`inline-flex items-center gap-1.5 overflow-hidden whitespace-nowrap ${props.class ?? ""}`}
      onKeyDown={(event) => {
        if (event.key === "Escape" && phase() === "confirm") {
          event.stopPropagation();
          go("idle");
        }
      }}
      onFocusOut={(event) => {
        if (transitioning || phase() !== "confirm") return;
        const related = event.relatedTarget as Node | null;
        if (related && root?.contains(related)) return;
        queueMicrotask(() => {
          if (transitioning || phase() !== "confirm") return;
          if (!root?.contains(document.activeElement)) go("idle");
        });
      }}
    >
      <Show when={phase() === "idle"}>
        <button
          type="button"
          ref={press}
          disabled={props.disabled}
          class={`ui-button ui-button-danger ui-button-${size()}`}
          onClick={() => go("confirm")}
        >
          <span class="ui-button-label">
            <Show when={props.icon}>{(ic) => <Icon icon={ic()} size={12} />}</Show>
            <span>{props.label}</span>
          </span>
        </button>
      </Show>
      <Show when={phase() === "confirm"}>
        <span class="text-xs text-fg-secondary px-1">{props.question}</span>
        <button
          type="button"
          ref={press}
          class={`ui-button ui-button-ghost ui-button-${size()}`}
          onClick={() => go("idle")}
        >
          <span class="ui-button-label">Cancel</span>
        </button>
        <button
          type="button"
          ref={(el) => {
            press(el);
            queueMicrotask(() => {
              if (phase() === "confirm") el.focus({ preventScroll: true });
              transitioning = false;
            });
          }}
          class={`ui-button ui-button-danger-solid ui-button-${size()}`}
          onClick={() => void confirm()}
        >
          <span class="ui-button-label">{props.confirmLabel ?? props.label}</span>
        </button>
      </Show>
      <Show when={phase() === "busy"}>
        <span
          class={`ui-button ui-button-secondary ui-button-${size()}`}
          aria-busy="true"
          role="status"
          aria-label="Working"
        >
          <span class="ui-spinner" />
        </span>
      </Show>
      <Show when={phase() === "done" || phase() === "error"}>
        <span
          class={`text-xs px-1.5 ${phase() === "done" ? "text-success" : "text-danger"}`}
          role="status"
        >
          {phase() === "done" ? "Done" : "Failed. Try again"}
        </span>
      </Show>
    </span>
  );
}
