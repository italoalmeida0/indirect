import { createEffect, For, Show } from "solid-js";
import { FloatMenu } from "../FloatMenu";
import { Icon as Iconify } from "../../../components/icon";
import { press } from "../../../ds/motion/press";
import { useComposerCtx, useTranscriptCtx } from "../../ctx";
import { resolveSkillIcon } from "../../utils/skillIcons";

export function ScrollOverlays() {
  const c = useComposerCtx();
  const t = useTranscriptCtx();
  let slashList: HTMLDivElement | undefined;
  let pointerPicked = false;
  let lastPointerX = Number.NaN;
  let lastPointerY = Number.NaN;
  createEffect(() => {
    const index = c.slashIndex();
    if (pointerPicked) {
      pointerPicked = false;
      return;
    }
    slashList?.querySelectorAll("button")[index]?.scrollIntoView({ block: "nearest" });
  });
  return (
<>
{/* Detached older-history pill or floating pin-at-bottom */}
<Show
  when={t.historyHasNewer?.()}
  fallback={
    <Show when={!t.isAtBottom() && t.messages().length > 0}>
      <div class="absolute bottom-full inset-x-0 mb-2 flex justify-center pointer-events-none z-30 px-4">
        <button
          type="button"
          ref={press}
          onClick={() => t.pinAtBottom()}
          class="pointer-events-auto inline-flex items-center gap-1.5 px-3 py-1 rounded-full text-xs font-medium bg-surface-raised/95 backdrop-blur-md border border-border text-fg-secondary shadow-raised hover:text-fg hover:border-border-strong transition-colors cursor-pointer"
        >
          <Iconify icon="iconoven:arrow-down" size={13} class="text-accent shrink-0" />
          <span>Jump to latest</span>
        </button>
      </div>
    </Show>
  }
>
  <div class="absolute bottom-full inset-x-0 mb-2 flex justify-center pointer-events-none z-30 px-4">
    <button
      type="button"
      ref={press}
      data-history-jump-latest
      onClick={() => t.reloadLatest()}
      class="pointer-events-auto inline-flex items-center gap-1.5 px-3 py-1 rounded-full text-xs font-medium bg-surface-raised/95 backdrop-blur-md border border-border text-fg-secondary shadow-raised hover:text-fg hover:border-border-strong transition-colors cursor-pointer"
    >
      <Iconify icon="iconoven:arrow-down" size={13} class="text-accent shrink-0" />
      <span>Viewing older history · <span class="text-fg">Jump to latest</span></span>
    </button>
  </div>
</Show>
{/* Slash Command Autocomplete Menu */}
<FloatMenu
  anchor={() => document.getElementById("rc-composer-box") ?? document.getElementById("rc-composer")}
  open={c.slashMatches().length > 0}
  onClose={() => c.dismissSlash()}
  onEscape={() => {
    c.dismissSlash();
    document.getElementById("rc-composer")?.focus();
  }}
  role="listbox"
  aria-label="Slash commands"
  placement="top-start"
  matchWidth
  gap={8}
  class="py-1.5 px-0 overflow-hidden"
>
  <div
    ref={slashList}
    data-slash-menu
    class="min-h-0 flex-1 max-h-72 overflow-y-auto overscroll-contain"
  >
    <For each={c.slashMatches()}>
      {(sc, idx) => {
        const active = () => idx() === c.slashIndex();
        const displayName = () => sc.cmd.replace(/^\//, "");
        return (
          <button
            type="button"
            ref={press}
            role="option"
            aria-selected={active()}
            data-slash-cmd={sc.cmd}
            data-rc-tip={sc.desc}
            onMouseDown={(e) => e.preventDefault()}
            onMouseMove={(e) => {
              if (e.clientX === lastPointerX && e.clientY === lastPointerY) return;
              lastPointerX = e.clientX;
              lastPointerY = e.clientY;
              if (c.slashIndex() !== idx()) {
                pointerPicked = true;
                c.setSlashIndex?.(idx());
              }
            }}
            onClick={() => c.pickSlash(sc.cmd)}
            class={`group/slash w-full text-left px-3 py-1.5 [@media(pointer:coarse)]:min-h-11 flex items-center gap-2.5 text-[13px] leading-snug transition-colors cursor-pointer ${
              active()
                ? "bg-surface-muted text-fg"
                : "text-fg-secondary hover:bg-surface-muted/70 hover:text-fg"
            }`}
          >
            <Iconify
              icon={resolveSkillIcon(sc.icon, false, "iconoven:sparkles")}
              size={15}
              class={`shrink-0 transition-colors ${
                active() ? "text-fg-secondary" : "text-fg-muted group-hover/slash:text-fg-secondary"
              }`}
            />
            <span class="font-medium text-fg shrink-0 max-w-[55%] truncate">{displayName()}</span>
            <span class="text-xs text-fg-muted truncate min-w-0 flex-1">{sc.desc}</span>
          </button>
        );
      }}
    </For>
  </div>
</FloatMenu>
</>
  );
}
