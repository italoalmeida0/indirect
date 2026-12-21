import { batch, createComputed, createMemo, untrack } from "solid-js";
import { createStore, reconcile } from "solid-js/store";
import { createRenderBlockBuilder } from "../transcript";
import type { ChatMessage, RenderBlock } from "../types";

export type ReconciledRenderBlock = RenderBlock & { id: string };

export interface ReconciledRenderBlocksOptions {
  /** Optional visibility gate (e.g. pause DOM-facing store reconciliation while document is hidden). */
  enabled?: () => boolean;
  /** Optional hook called right before store updates apply (e.g. `transcriptScroll.preserveReadingPosition`). */
  onBeforeApply?: () => void;
}

/**
 * Incrementally reconciled Solid store of `RenderBlock` entries.
 *
 * Preserves exact store proxy identities across streaming `text_delta`,
 * `reasoning_delta`, `tool_use_args`, `tool_call`, `tool_result`, and
 * `session_data` / `session_content` refreshes so `<StreamingMarkdown>` /
 * `<TarnavMarkdown>` incremental state, disclosure toggles, and tool scroll
 * positions never wipe or flicker.
 */
export function createReconciledRenderBlocks(
  messages: () => ChatMessage[],
  opts: ReconciledRenderBlocksOptions = {},
) {
  const buildRenderBlocks = createRenderBlockBuilder();
  const [renderState, setRenderState] = createStore<{ blocks: ReconciledRenderBlock[] }>({
    blocks: [],
  });
  let prevRawBlocks: ReconciledRenderBlock[] = [];
  let prevRawById = new Map<string, ReconciledRenderBlock>();
  let prevProxyById = new Map<string, ReconciledRenderBlock>();

  function reset() {
    prevRawBlocks = [];
    prevRawById.clear();
    prevProxyById.clear();
    buildRenderBlocks([]);
    setRenderState("blocks", []);
  }

  createComputed(() => {
    if (opts.enabled && !opts.enabled()) return;
    const nextRaw = buildRenderBlocks(messages()) as ReconciledRenderBlock[];

    let sameIds = nextRaw.length === prevRawBlocks.length;
    if (sameIds) {
      for (let i = 0; i < nextRaw.length; i++) {
        const id = nextRaw[i]!.id || nextRaw[i]!.msg.id;
        const prevId = prevRawBlocks[i]!.id || prevRawBlocks[i]!.msg.id;
        if (id !== prevId) {
          sameIds = false;
          break;
        }
      }
    }

    if (sameIds) {
      let firstChangedIdx = -1;
      let lastChangedIdx = -1;
      for (let i = 0; i < nextRaw.length; i++) {
        if (nextRaw[i] !== prevRawBlocks[i]) {
          if (firstChangedIdx === -1) firstChangedIdx = i;
          lastChangedIdx = i;
        }
      }
      if (firstChangedIdx === -1) {
        prevRawBlocks = nextRaw;
        return;
      }
      // Appending/streaming into ONLY the tail block below the viewport cannot
      // shift blocks above it when overflow-anchor is disabled, so skip
      // preserveReadingPosition's layout measurement pass.
      const onlyTailChanged =
        firstChangedIdx === nextRaw.length - 1 && lastChangedIdx === nextRaw.length - 1;
      if (!onlyTailChanged) {
        opts.onBeforeApply?.();
      }
      batch(() => {
        for (let i = firstChangedIdx; i <= lastChangedIdx; i++) {
          const block = nextRaw[i]!;
          if (block === prevRawBlocks[i]) continue;
          const blockWithId = block.id ? block : { ...block, id: block.msg.id };
          setRenderState("blocks", i, reconcile(blockWithId, { merge: true }));
          const id = blockWithId.id;
          prevRawById.set(id, block);
          prevProxyById.set(id, untrack(() => renderState.blocks[i]!));
        }
      });
      prevRawBlocks = nextRaw;
      return;
    }

    opts.onBeforeApply?.();
    const nextStoreList: ReconciledRenderBlock[] = new Array(nextRaw.length);
    const nextRawMap = new Map<string, ReconciledRenderBlock>();
    const nextProxyMap = new Map<string, ReconciledRenderBlock>();
    const dirtyIndices: number[] = [];

    for (let i = 0; i < nextRaw.length; i++) {
      const block = nextRaw[i]!;
      const id = block.id || block.msg.id;
      const prevRaw = prevRawById.get(id);
      const prevProxy = prevProxyById.get(id);
      if (prevRaw === block && prevProxy) {
        nextStoreList[i] = prevProxy;
      } else if (prevProxy) {
        nextStoreList[i] = prevProxy;
        dirtyIndices.push(i);
      } else {
        nextStoreList[i] = block.id ? block : { ...block, id };
      }
      nextRawMap.set(id, block);
    }

    batch(() => {
      setRenderState("blocks", nextStoreList);
      for (let k = 0; k < dirtyIndices.length; k++) {
        const idx = dirtyIndices[k]!;
        const block = nextRaw[idx]!;
        const blockWithId = block.id ? block : { ...block, id: block.msg.id };
        setRenderState("blocks", idx, reconcile(blockWithId, { merge: true }));
      }
      untrack(() => {
        for (let i = 0; i < nextRaw.length; i++) {
          const id = nextRaw[i]!.id || nextRaw[i]!.msg.id;
          nextProxyMap.set(id, renderState.blocks[i]!);
        }
      });
    });

    prevRawBlocks = nextRaw;
    prevRawById = nextRawMap;
    prevProxyById = nextProxyMap;
  });

  const blocks = () => renderState.blocks;
  const lastBlockId = createMemo(() => {
    const list = renderState.blocks;
    if (list.length === 0) return "";
    const last = list[list.length - 1]!;
    return last.id || last.msg.id;
  });

  return {
    blocks,
    lastBlockId,
    state: renderState,
    reset,
  };
}
