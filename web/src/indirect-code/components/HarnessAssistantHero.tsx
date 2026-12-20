import { createMemo, For } from "solid-js";
import { Icon as Iconify } from "../../components/icon";
import { press } from "../../ds/motion/press";
import { useComposerCtx, useSession, useUI } from "../ctx";
import {
  HARNESS_ASSISTANT_SUBTITLE,
  harnessStartersFor,
  type HarnessStarterChip,
} from "../utils/harnessAssistant";

export function HarnessAssistantHero() {
  const c = useComposerCtx();
  const s = useSession();
  const ui = useUI();

  const source = createMemo(() => s.harnessStarterSource?.() ?? "settings");
  const starters = createMemo(() => harnessStartersFor(source()));

  const applyStarter = (chip: HarnessStarterChip) => {
    c.setInputPrompt(chip.prompt);
    if (ui.composerCollapsed?.()) {
      ui.setComposerCollapsed?.(false);
    }
    const focusComposer = () => {
      try {
        const el = document.querySelector<HTMLTextAreaElement>("#rc-composer");
        if (el) {
          el.focus();
          el.setSelectionRange(chip.prompt.length, chip.prompt.length);
        }
      } catch {}
    };
    if (typeof requestAnimationFrame === "function") {
      requestAnimationFrame(focusComposer);
    } else {
      focusComposer();
    }
  };

  return (
    <section
      aria-label="Harness Assistant"
      data-harness-assistant-hero=""
      data-harness-starter-source={source()}
      class={`w-full ${ui.convWidthClass?.() ?? "max-w-3xl"} mx-auto`}
    >
      <div class="mx-auto max-w-xl text-center">
        <div class="inline-flex items-center gap-2 rounded-pill border border-border bg-surface-subtle px-3 py-1 text-xs font-medium text-fg">
          <span class="inline-flex h-5 w-5 items-center justify-center rounded-full bg-accent-subtle text-accent">
            <Iconify icon="iconoven:wrench" size={12} />
          </span>
          <span>Harness Assistant</span>
        </div>
        <p class="mt-3 text-[13px] leading-relaxed text-fg-secondary">
          {HARNESS_ASSISTANT_SUBTITLE}
        </p>
        <div
          role="group"
          aria-label="Suggested prompts"
          class="mt-5 flex flex-wrap items-center justify-center gap-2"
        >
          <For each={starters()}>
            {(chip) => (
              <button
                type="button"
                ref={press}
                data-harness-starter-chip={chip.id}
                onClick={() => applyStarter(chip)}
                class="group inline-flex items-center gap-1.5 rounded-panel border border-border bg-surface px-3 py-1.5 text-left text-xs font-medium text-fg-secondary transition-colors hover:border-border-strong hover:bg-surface-subtle hover:text-fg focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring cursor-pointer"
              >
                <Iconify
                  icon={chip.icon}
                  size={13}
                  class="shrink-0 text-accent/85 group-hover:text-accent transition-colors"
                />
                <span>{chip.label}</span>
              </button>
            )}
          </For>
        </div>
      </div>
    </section>
  );
}
