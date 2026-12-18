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
  const isOpen = () => activeIdx() !== null && screenshots().length > 0;

  const items = createMemo<LightboxItem[]>(() =>
    screenshots().map((shot) => {
      const baseName = shot.path.split(/[\\/]/).pop() || `swarm-${shot.seq || 0}.png`;
      return {
        id: shot.id || `${shot.seq}:${shot.path}`,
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
    }),
  );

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
