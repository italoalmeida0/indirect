import { createEffect, createMemo, For, Show, useContext } from "solid-js";
import { createStore, reconcile } from "solid-js/store";
import { TarnavMarkdown } from "./TarnavMarkdown";
import { GenerativeUiWidget } from "./generative-ui/renderer";
import type { WidgetAiContext, WidgetAttachPayload, WidgetAttachmentSummary } from "./generative-ui/bridge";
import {
  frozenDuplicateSegmentIds,
  splitGenerativeUiSegments,
  withGenerativeUiSegmentIds,
  type GenerativeUiSegmentWithId,
} from "./generative-ui/dsl";
import { ComposerCtx, HostCtx, SessionCtx, UICtx } from "../ctx";
import { EFFORT_SPECS } from "../utils/effortSpec";
import { hasNonWhitespace } from "../live";
import type { LocalFileLinkRef } from "../utils/swarmTools";

/**
 * Transcript adapter: the actual markdown renderer is TarnavMarkdown, with
 * one extra capability — a fenced ```generative_ui code block is NOT rendered
 * as code, it is mounted as a live interactive widget (Generative UI DSL).
 *
 * Segments live in a reconciled store (same pattern as renderToolSegs):
 * TarnavMarkdown is a stateful incremental parser, so its instance must
 * survive every streamed token. A plain <For> over freshly split objects
 * remounts it per token — full reparse, visible flashing.
 */
export function StreamingMarkdown(props: {
  children?: string;
  streaming?: boolean;
  active?: boolean;
  class?: string;
  /** Thinking-only minimal parser (headings, lists, code; leaves emphasis/tables/links/LaTeX literal). */
  basic?: boolean;
  /** Compact lightweight Markdown for tool/board/goal prose: renders bold/italic/lists/code/tables/links with LaTeX/math and Generative UI widgets disabled. */
  compact?: boolean;
  /** Disable inner code-fence / table scroll containers when mounted inside a scrolling ToolBody. */
  noNestedScroll?: boolean;
  /** Optional explicit session scope for local Markdown image hydration. */
  sessionId?: string;
  /** Optional handler when a local Markdown file link is clicked. */
  onOpenLocalFile?: (ref: LocalFileLinkRef) => void;
}) {
  // Basic (thinking) and compact (tool/board/goal prose) never mount Generative
  // UI widgets: skip widget context reads, store allocation, and segment splits.
  if (props.basic || props.compact) {
    return (
      <TarnavMarkdown
        embedded
        mode={props.basic ? "basic" : "compact"}
        streaming={props.streaming}
        active={props.active}
        class={
          props.class
            ? `${props.class} [&>*:first-child]:mt-0! [&>*:last-child]:mb-0!`
            : "[&>*:first-child]:mt-0! [&>*:last-child]:mb-0!"
        }
        noNestedScroll={props.noNestedScroll}
        sessionId={props.sessionId}
        onOpenLocalFile={props.onOpenLocalFile}
      >
        {props.children}
      </TarnavMarkdown>
    );
  }
  const composer = useContext(ComposerCtx);
  const host = useContext(HostCtx);
  const session = useContext(SessionCtx);
  const ui = useContext(UICtx);
  const aiEfforts = EFFORT_SPECS.map((e) => ({
    id: e.level,
    label: e.title,
    description: e.desc,
  }));
  const aiContext = (): (WidgetAiContext & { hostId?: string }) | undefined => {
    if (!composer) return undefined;
    return {
      hostId: host?.activeHostId?.() || undefined,
      model: composer.activeModel(),
      modelName: composer.activeModelName(),
      effort: composer.effort(),
      efforts: aiEfforts,
      models: (composer.models?.() ?? []).map((m) => ({
        id: m.id,
        name: m.name,
        provider: m.provider,
        context: m.context,
        output: m.output,
      })),
    };
  };
  const handleAttach = (owner: string, payload: WidgetAttachPayload) => {
    if (!composer?.upsertWidgetAttachment) return;
    const res = composer.upsertWidgetAttachment({
      owner,
      slot: payload.key,
      name: payload.name,
      mime: payload.mime,
      content: payload.content,
      dataUrl: payload.dataUrl,
    });
    if (res.ok && !res.updated) {
      if (ui?.composerCollapsed?.()) ui.setComposerCollapsed(false);
      ui?.toast?.(`Attached ${payload.name} to prompt`, "ok");
    }
  };
  const handleDetach = (owner: string, key?: string) => {
    composer?.removeWidgetAttachment?.(owner, key);
  };
  const attachmentsFor = (owner: string): WidgetAttachmentSummary[] => {
    const list = composer?.pendingAttachments?.() ?? [];
    const out: WidgetAttachmentSummary[] = [];
    for (const a of list) {
      if (a.widgetOwner !== owner) continue;
      out.push({
        key: a.widgetSlot,
        name: a.name,
        mime: a.mime,
        size: a.size,
        updatedAt: a.updatedAt,
      });
    }
    return out;
  };
  // Widget source access (WS get_widget) — only when the page mounted the
  // contexts (plain fixtures render the static card).
  const widgetCtx = () => {
    const sid = session?.activeSessionId?.();
    const hid = host?.activeHostId?.();
    const send = host?.send;
    if (!sid || !hid || !send) return undefined;
    return { send: send as (payload: { type: "get_widget"; sessionId: string; requestId: string; widgetId: string }) => void, hostId: hid, sessionId: sid };
  };
  const split = createMemo(() =>
    withGenerativeUiSegmentIds(splitGenerativeUiSegments(props.children || "")),
  );
  // Duplicate fences for the same widget_id: only the LAST mounts live
  // (earlier duplicates freeze — see frozenDuplicateSegmentIds).
  const frozenIds = createMemo(() => frozenDuplicateSegmentIds(split()), undefined, {
    equals: (prev, next) => {
      if (prev.size !== next.size) return false;
      for (const id of prev) {
        if (!next.has(id)) return false;
      }
      return true;
    },
  });
  const [state, setState] = createStore<{ segs: GenerativeUiSegmentWithId[] }>({
    segs: split(),
  });
  createEffect(() => {
    setState("segs", reconcile(split(), { merge: true }));
  });
  return (
    <For each={state.segs}>
      {(seg) =>
        seg.kind === "md" ? (
          <Show when={hasNonWhitespace(seg.text)}>
            <TarnavMarkdown embedded streaming={props.streaming} active={props.active} class={props.class} noNestedScroll={props.noNestedScroll} sessionId={props.sessionId} onOpenLocalFile={props.onOpenLocalFile}>
              {seg.text}
            </TarnavMarkdown>
          </Show>
        ) : (
          <GenerativeUiWidget
            body={() => seg.body}
            streaming={() => !!props.streaming && !seg.closed}
            frozen={() => frozenIds().has(seg.id)}
            ctx={widgetCtx()}
            ownerKey={seg.id}
            onSendPrompt={(text) => {
              void composer?.sendWidgetPrompt(text);
            }}
            onPrefillPrompt={(text) => composer?.setInputPrompt(text)}
            onAttach={composer ? handleAttach : undefined}
            onDetach={composer ? handleDetach : undefined}
            widgetAttachments={composer ? attachmentsFor : undefined}
            aiContext={composer ? aiContext : undefined}
          />
        )
      }
    </For>
  );
}
