import { createMemo, useContext } from "solid-js";
import { SwarmCtx } from "../../ctx";
import type { LightboxItem } from "../../hooks/useImageLightbox";
import { ImageLightbox } from "../ImageLightbox";

/**
 * Swarm Screenshot Lightbox powered by the shared fullscreen Zoom/Pan `ImageLightbox`.
 * Preserves side-by-side Before/Selected Compare mode, `#seq` board jump, Retry,
 * filmstrip, and `data-swarm-lightbox` / `data-lightbox-*` test contracts (zero `data-usal`).
 */
export function SwarmLightbox() {
  const swarm = useContext(SwarmCtx);
  if (!swarm) return null;

  const screenshots = createMemo(() => swarm.activeSwarm()?.screenshots ?? []);
  const activeIdx = () => swarm.lightboxIndex();
  const isOpen = createMemo(() => activeIdx() !== null && screenshots().length > 0);

  let prevByKey = new Map<
    string,
    {
      item: LightboxItem;
      id: string;
      path: string;
      seq: number;
      caption: string;
      agent: string;
    }
  >();

  const items = createMemo<LightboxItem[]>((prev) => {
    const list = screenshots();
    const nextCache = new Map<
      string,
      {
        item: LightboxItem;
        id: string;
        path: string;
        seq: number;
        caption: string;
        agent: string;
      }
    >();
    const next: LightboxItem[] = new Array(list.length);
    let same = prev !== undefined && prev.length === list.length;

    for (let i = 0; i < list.length; i++) {
      const shot = list[i]!;
      const key = shot.id || shot.path;
      const itemId = shot.id || `${shot.seq}:${shot.path}`;
      const caption = shot.caption || "";
      const agent = shot.agent || "";
      const cached = prevByKey.get(key);

      let item: LightboxItem;
      if (
        cached &&
        cached.id === itemId &&
        cached.path === shot.path &&
        cached.seq === shot.seq &&
        cached.caption === caption &&
        cached.agent === agent
      ) {
        item = cached.item;
      } else {
        const baseName = shot.path.split(/[\\/]/).pop() || `swarm-${shot.seq || 0}.png`;
        item = {
          id: itemId,
          title: shot.caption || baseName,
          caption: shot.caption || shot.path,
          alt: shot.caption || `Swarm screenshot by ${shot.agent}`,
          downloadName: baseName,
          seq: shot.seq,
          agent: shot.agent,
          src: () => swarm.screenshotUrl(shot.path),
          loading: () => swarm.screenshotLoading(shot.path),
          error: () => swarm.screenshotError(shot.path) || undefined,
          onEnsure: () => swarm.ensureScreenshot(shot.path),
          onRetry: () => swarm.retryScreenshot(shot.path),
          ...(shot.seq > 0
            ? {
                onJumpSeq: () => {
                  swarm.closeLightbox();
                  void swarm.openAtSeq(shot.seq);
                },
              }
            : {}),
        };
      }

      next[i] = item;
      nextCache.set(key, {
        item,
        id: itemId,
        path: shot.path,
        seq: shot.seq,
        caption,
        agent,
      });
      if (same && prev![i] !== item) same = false;
    }

    prevByKey = nextCache;
    return same && prev ? prev : next;
  });

  return (
    <ImageLightbox
      open={isOpen()}
      items={items()}
      index={activeIdx() ?? 0}
      onIndexChange={(idx) => swarm.openLightbox(idx)}
      onClose={() => swarm.closeLightbox()}
      compareEnabled
      dataSwarmLightbox
    />
  );
}
