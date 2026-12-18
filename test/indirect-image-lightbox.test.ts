import { beforeAll, describe, expect, test } from "bun:test";
import { readFileSync } from "fs";
import path from "path";
import { createRoot } from "solid-js";
import { createBlobUrlCache } from "../web/src/indirect-code/utils/blobUrlCache";
import {
  applyPinchTransform,
  applyWheelZoom,
  canPanViewport,
  clampPan,
  computeFitScale,
  computeViewportMetrics,
  fitTransform,
  formatZoomPercent,
  isAtActualPixels,
  isAtFit,
  panByDelta,
  stepZoom,
  toggleActualPixels,
  toggleDoubleClickZoom,
  zoomAroundPoint,
} from "../web/src/indirect-code/utils/lightboxViewport";
import {
  parseLocalMarkdownImagePath,
  safeMarkdownUrl,
} from "../web/src/indirect-code/utils/swarmTools";
import { parseContentBlocks } from "../web/src/indirect-code/utils/wire";
import {
  formatImageCropBadge,
  formatImageMetaBadge,
  formatImagePdfBadge,
  parseImageReadDetails,
  parseInspectImagesView,
} from "../web/src/indirect-code/transcript";
import { createImageLightbox } from "../web/src/indirect-code/hooks/useImageLightbox";
import { projectNavLayers } from "../web/src/indirect-code/hooks/useBackNavigation";
import { createReview } from "../web/src/indirect-code/hooks/useReview";
import type { DaemonCommand } from "../web/src/indirect-code/daemon-protocol";

const ROOT = path.resolve(import.meta.dir, "..");
const FULL_SHA = "a".repeat(64);

describe("ImageLightbox viewport zoom/pan math", () => {
  const stage = { width: 1000, height: 600 };
  const largeImg = { width: 2000, height: 1200 };
  const smallImg = { width: 300, height: 200 };

  test("computeFitScale fits large images inside padded stage and never upscales small images past 1:1", () => {
    const largeFit = computeFitScale(largeImg, stage, 24);
    expect(largeFit).toBeCloseTo(Math.min((1000 - 48) / 2000, (600 - 48) / 1200), 6);
    expect(largeFit).toBeLessThan(1);

    const smallFit = computeFitScale(smallImg, stage, 24);
    expect(smallFit).toBe(1);
  });

  test("min/max scale bounds match specification", () => {
    const m = computeViewportMetrics(largeImg, stage, 24);
    expect(m.minScale).toBeCloseTo(Math.min(m.fitScale * 0.5, 0.1), 6);
    expect(m.maxScale).toBeCloseTo(Math.max(8, m.fitScale * 10), 6);
  });

  test("cursor-anchored wheel zoom preserves the exact image pixel under the cursor", () => {
    const m = computeViewportMetrics(largeImg, stage, 24);
    // Start zoomed slightly so pan isn't clamped at stage boundary during anchor verification
    const initial = { scale: 1, tx: 0, ty: 0 };
    const anchor = { x: 680, y: 210 };
    const cx = m.stage.width / 2;
    const cy = m.stage.height / 2;
    const imgPtBeforeX = (anchor.x - cx - initial.tx) / initial.scale;
    const imgPtBeforeY = (anchor.y - cy - initial.ty) / initial.scale;

    const zoomed = applyWheelZoom(
      initial,
      { deltaY: -120, deltaMode: 0, ctrlKey: false, anchor },
      m,
    );
    expect(zoomed.scale).toBeGreaterThan(initial.scale);
    const imgPtAfterX = (anchor.x - cx - zoomed.tx) / zoomed.scale;
    const imgPtAfterY = (anchor.y - cy - zoomed.ty) / zoomed.scale;
    expect(imgPtAfterX).toBeCloseTo(imgPtBeforeX, 4);
    expect(imgPtAfterY).toBeCloseTo(imgPtBeforeY, 4);

    // Trackpad pinch (ctrlKey: true) zooms more sensitively per unit deltaY
    const pinchZoomed = applyWheelZoom(
      initial,
      { deltaY: -40, deltaMode: 0, ctrlKey: true, anchor },
      m,
    );
    expect(pinchZoomed.scale).toBeGreaterThan(initial.scale * 1.25);

    // Extreme wheel zoom clamps strictly within [minScale, maxScale]
    let hi = initial;
    for (let i = 0; i < 40; i++) {
      hi = applyWheelZoom(hi, { deltaY: -240, ctrlKey: true, anchor }, m);
    }
    expect(hi.scale).toBeLessThanOrEqual(m.maxScale);

    let lo = initial;
    for (let i = 0; i < 40; i++) {
      lo = applyWheelZoom(lo, { deltaY: 240, ctrlKey: true, anchor }, m);
    }
    expect(lo.scale).toBeGreaterThanOrEqual(m.minScale);
  });

  test("pan clamp keeps images centered when smaller than stage and prevents losing image off-screen when zoomed", () => {
    const m = computeViewportMetrics(largeImg, stage, 24);
    // At fitScale, rendered image is smaller than stage -> tx/ty clamp to 0
    const fit = fitTransform(m);
    expect(canPanViewport(fit, m)).toBe(false);
    expect(clampPan(400, -300, fit.scale, m)).toEqual({ tx: 0, ty: 0 });

    // At 1:1 (2000x1200 in 1000x600 stage), maxTx = 500, maxTy = 300
    const oneToOne = { scale: 1, tx: 0, ty: 0 };
    expect(canPanViewport(oneToOne, m)).toBe(true);
    expect(panByDelta(oneToOne, 9999, -9999, m)).toEqual({ scale: 1, tx: 500, ty: -300 });
    expect(panByDelta(oneToOne, -150, 75, m)).toEqual({ scale: 1, tx: -150, ty: 75 });
  });

  test("double-click toggles Fit <-> 1:1 for large images and Fit <-> 2x for small images, anchored at click point", () => {
    const mLarge = computeViewportMetrics(largeImg, stage, 24);
    expect(mLarge.fitScale).toBeLessThan(0.85);
    const fitLarge = fitTransform(mLarge);
    const clicked = toggleDoubleClickZoom(fitLarge, { x: 750, y: 200 }, mLarge);
    expect(clicked.scale).toBeCloseTo(1, 5);
    expect(isAtActualPixels(clicked)).toBe(true);
    // Second double-click resets cleanly to Fit
    const reset = toggleDoubleClickZoom(clicked, { x: 750, y: 200 }, mLarge);
    expect(isAtFit(reset, mLarge.fitScale)).toBe(true);
    expect(reset.tx).toBe(0);
    expect(reset.ty).toBe(0);

    // Small image (fitScale === 1 >= 0.85) zooms to 2x fitScale
    const mSmall = computeViewportMetrics(smallImg, stage, 24);
    expect(mSmall.fitScale).toBe(1);
    const zoomedSmall = toggleDoubleClickZoom(fitTransform(mSmall), { x: 500, y: 300 }, mSmall);
    expect(zoomedSmall.scale).toBeCloseTo(2, 5);
    expect(formatZoomPercent(zoomedSmall.scale)).toBe("200%");
  });

  test("stepZoom, toggleActualPixels, and multi-touch pinch+midpoint pan work accurately", () => {
    const m = computeViewportMetrics(largeImg, stage, 24);
    const fit = fitTransform(m);
    const steppedIn = stepZoom(fit, 1, m);
    expect(steppedIn.scale).toBeGreaterThan(fit.scale);
    const steppedBack = stepZoom(steppedIn, -1, m);
    expect(steppedBack.scale).toBeCloseTo(fit.scale, 4);

    const actual = toggleActualPixels(fit, m);
    expect(actual.scale).toBe(1);
    const backToFit = toggleActualPixels(actual, m);
    expect(isAtFit(backToFit, m.fitScale)).toBe(true);

    // Multi-touch pinch spreading fingers 2x apart doubles scale and shifts by midpoint delta
    const pinched = applyPinchTransform(
      { scale: 1, tx: 0, ty: 0 },
      { x: 450, y: 300 },
      { x: 550, y: 300 },
      { x: 420, y: 310 },
      { x: 620, y: 310 },
      m,
    );
    expect(pinched.scale).toBeCloseTo(2, 4);
    // Midpoint moved (+20, +10) from (500, 300) to (520, 310)
    expect(pinched.tx).toBeCloseTo(20, 4);
    expect(pinched.ty).toBeCloseTo(10, 4);

    // zoomAroundPoint clamps absurd target scales cleanly
    expect(zoomAroundPoint(fit, 999, { x: 500, y: 300 }, m).scale).toBe(m.maxScale);
    expect(zoomAroundPoint(fit, 0.0001, { x: 500, y: 300 }, m).scale).toBe(m.minScale);
  });
});

describe("Local Markdown image URL sanitizer (swarmTools.ts)", () => {
  test("allows safe relative, POSIX/Windows absolute, $BRAIN_DIR, $SWARM_SCRATCH, and file:/// raster images", () => {
    const validLocalPaths = [
      "screenshots/home.png",
      "./out/chart.jpg",
      "assets/ui.WEBP",
      "captures/anim.gif?v=2#top",
      "renders/frame.bmp",
      "/Users/alice/project/plot.png",
      "C:/Users/alice/project/chart.jpeg",
      "D:\\shots\\hero.png",
      "$BRAIN_DIR/output/diff.png",
      "${BRAIN_DIR}/chart.webp",
      "$SWARM_SCRATCH/qa/desktop.png",
      "file:///Users/alice/shot.png",
      "file:///C:/Users/alice/shot.JPG?t=123",
    ];
    for (const p of validLocalPaths) {
      expect(parseLocalMarkdownImagePath(p)).toBe(p);
      expect(safeMarkdownUrl(p, true)).toBe(p);
    }

    // External http(s) images remain allowed and are NOT classified as local paths
    expect(parseLocalMarkdownImagePath("https://example.com/photo.png")).toBeNull();
    expect(safeMarkdownUrl("https://example.com/photo.png", true)).toBe(
      "https://example.com/photo.png",
    );
    expect(safeMarkdownUrl("http://cdn.example.com/image?id=42", true)).toBe(
      "http://cdn.example.com/image?id=42",
    );
  });

  test("strictly blocks javascript:, vbscript:, data:, swarm:, .svg, protocol-relative //, and non-image paths", () => {
    const blocked = [
      "javascript:alert(1)",
      "javascript:alert('x.png')",
      "vbscript:msgbox(1)",
      "data:image/png;base64,iVBORw0KGgo=",
      "data:image/svg+xml,<svg/>",
      "blob:https://example.com/123.png",
      "swarm:board",
      "swarm:board/42",
      "icon.svg",
      "./assets/logo.SVG",
      "/tmp/vector.svg?raw=1",
      "file:///tmp/evil.svg",
      "README.md",
      ".env",
      "config.json",
      "//evil.example.com/shot.png",
      "\\\\server\\share\\shot.png",
      ".png",
      "",
    ];
    for (const p of blocked) {
      expect(parseLocalMarkdownImagePath(p)).toBeNull();
      expect(safeMarkdownUrl(p, true)).toBeNull();
    }
  });
});

describe("wire.ts CAS extraction, parseImageReadDetails (crop/PDF/CAS), and parseInspectImagesView", () => {
  test("parseContentBlocks extracts CAS ImageBlock metadata from tool_result.content without polluting toolResult text", () => {
    const walEnvelope =
      `<tool_result type="ok" media="image/png" width="1200" height="800" bytes="64000" ` +
      `crop_region="0.50,0.00,1.00,0.50" crop_px="960,0,1920,540" pdf_page="3" pdf_pages="12" pdf_dpi="300">` +
      `Read image file [image/png]</tool_result>`;

    const blocks = parseContentBlocks({
      role: "tool",
      content: [
        {
          type: "tool_result",
          tool_use_id: "call_cas_1",
          content: [
            { type: "text", text: walEnvelope },
            {
              type: "image",
              blobSha256: FULL_SHA,
              mediaType: "image/png",
              width: 1200,
              height: 800,
              byteLen: 64000,
            },
          ],
        },
      ],
    });

    expect(blocks).toHaveLength(1);
    expect(blocks[0]?.toolResult).toBe("Read image file [image/png]");
    expect(blocks[0]?.toolResult).not.toContain("[image image/png]");
    expect(blocks[0]?.imageSha256).toBe(FULL_SHA);
    expect(blocks[0]?.toolDetails?.blob_sha256).toBe(FULL_SHA);
    expect(blocks[0]?.toolDetails?.resultImages).toEqual([
      {
        blobSha256: FULL_SHA,
        mediaType: "image/png",
        width: 1200,
        height: 800,
        byteLen: 64000,
      },
    ]);

    const parsed = parseImageReadDetails({
      args: { path: "docs/manual.pdf", page: 3 },
      output: blocks[0]!.toolResult!,
      details: blocks[0]!.toolDetails,
      env: blocks[0]!.toolDetails?.env,
      hasResult: true,
      isError: false,
    });
    expect(parsed).toBeDefined();
    expect(parsed?.blobSha256).toBe(FULL_SHA);
    expect(parsed?.pdfPage).toBe(3);
    expect(parsed?.pdfPages).toBe(12);
    expect(parsed?.pdfDpi).toBe(300);
    expect(parsed?.cropRegion).toEqual({ x1: 0.5, y1: 0, x2: 1, y2: 0.5 });
    expect(parsed?.cropRect).toEqual({
      x1: 960,
      y1: 0,
      x2: 1920,
      y2: 540,
      width: 960,
      height: 540,
    });
    expect(formatImagePdfBadge(parsed!)).toBe("p. 3/12 · 300 DPI");
    expect(formatImageCropBadge(parsed!.cropRegion)).toBe("crop 0.50,0.00–1.00,0.50");
    expect(formatImageMetaBadge(parsed!)).toBe("p. 3/12 · 300 DPI · crop 0.50,0.00–1.00,0.50");
  });

  test("parseImageReadDetails checks detailMedia/envMedia BEFORE env?.page so explicit image reads are never misclassified as text pagination", () => {
    const parsed = parseImageReadDetails({
      args: { path: "docs/spec.pdf", page: 2 },
      output: "Read image file [image/png]",
      details: {
        media: "image/png",
        width: 1568,
        height: 1100,
        pdf_page: 2,
        pdf_pages: 8,
        pdf_dpi: 240,
        blob_sha256: FULL_SHA,
      },
      // Even if a legacy/unexpected env.page attr were present, explicit image media wins
      env: { media: "image/png", page: "2" },
      hasResult: true,
      isError: false,
    });
    expect(parsed).toBeDefined();
    expect(parsed?.media).toBe("image/png");
    expect(parsed?.pdfPage).toBe(2);
    expect(parsed?.pdfPages).toBe(8);
    expect(parsed?.pdfDpi).toBe(240);
    expect(parsed?.blobSha256).toBe(FULL_SHA);
  });

  test("parseInspectImagesView parses region, regions_count, and pdf_page from details, env, and args", () => {
    const view1 = parseInspectImagesView(
      {
        prompt: "Check header icons",
        paths: ["docs/blueprint.pdf"],
        page: 4,
        region: { x1: 0, y1: 0, x2: 1, y2: 0.2 },
      },
      "All icons aligned.",
      {
        images_count: 1,
        pdf_page: 4,
        region: { x1: 0, y1: 0, x2: 1, y2: 0.2 },
      },
    );
    expect(view1.pdfPage).toBe(4);
    expect(view1.region).toEqual({ x1: 0, y1: 0, x2: 1, y2: 0.2 });

    const view2 = parseInspectImagesView(
      {
        prompt: "Inspect 3 regions",
        paths: ["shots/page.png"],
        regions: [
          { x1: 0, y1: 0, x2: 0.5, y2: 0.5 },
          { x1: 0.5, y1: 0, x2: 1, y2: 0.5 },
          { x1: 0, y1: 0.5, x2: 1, y2: 1 },
        ],
      },
      "Summary.",
      {
        env: { images: "3", regions: "3", pdf_page: "2" },
      },
    );
    expect(view2.regionsCount).toBe(3);
    expect(view2.pdfPage).toBe(2);
  });
});

describe("Session image relay cache (get_session_image -> session_image_data)", () => {
  test("deduplicates concurrent requests, resolves with dimensions/bytes, supports retry and session eviction", async () => {
    const sent: DaemonCommand[] = [];
    const revoked: string[] = [];
    let seq = 0;

    const cache = createBlobUrlCache({
      requestTimeoutMs: 500,
      createObjectURL: () => `blob:session-img/${++seq}`,
      revokeObjectURL: (u) => revoked.push(u),
    });

    const p1 = cache.resolveSessionImage("s1", "shots/home.png", (c) => sent.push(c));
    const p2 = cache.resolveSessionImage("s1", "shots/home.png", (c) => sent.push(c));
    expect(sent).toHaveLength(1);
    expect(sent[0]).toMatchObject({
      type: "get_session_image",
      sessionId: "s1",
      path: "shots/home.png",
    });
    expect(cache.isSessionImageLoading("s1", "shots/home.png")).toBe(true);

    cache.noteSessionImageData({
      requestId: sent[0]!.requestId,
      sessionId: "s1",
      path: "shots/home.png",
      mediaType: "image/png",
      data: btoa("fake-png-bytes"),
      sha256: FULL_SHA,
      width: 1920,
      height: 1080,
      bytes: 12345,
    });

    const [r1, r2] = await Promise.all([p1, p2]);
    expect(r1).toEqual(r2);
    expect(r1.ok).toBe(true);
    if (r1.ok) {
      expect(r1.entry.url).toBe("blob:session-img/1");
      expect(r1.entry.width).toBe(1920);
      expect(r1.entry.height).toBe(1080);
      expect(r1.entry.bytes).toBe(12345);
      expect(r1.entry.mediaType).toBe("image/png");
      expect(r1.entry.sha256).toBe(FULL_SHA);
    }
    expect(cache.getSessionImage("s1", "shots/home.png")?.url).toBe("blob:session-img/1");

    // Error response caches failure until forceRetry
    const pErr = cache.resolveSessionImage("s1", "missing.png", (c) => sent.push(c));
    expect(sent).toHaveLength(2);
    cache.noteSessionImageData({
      requestId: sent[1]!.requestId,
      sessionId: "s1",
      path: "missing.png",
      error: "File not found",
    });
    const errRes = await pErr;
    expect(errRes).toEqual({ ok: false, error: "File not found" });
    expect(cache.getSessionImageError("s1", "missing.png")).toBe("File not found");

    // Session eviction revokes blob URLs and cancels pending requests
    const pPending = cache.resolveSessionImage("s1", "slow.png", (c) => sent.push(c));
    cache.evictSession("s1");
    expect(revoked).toContain("blob:session-img/1");
    expect(cache.getSessionImage("s1", "shots/home.png")).toBeUndefined();
    expect(await pPending).toEqual({ ok: false, error: "Session changed" });
  });
});

describe("ImageLightbox controller, Back-navigation priority, Review image routing & DS hygiene", () => {
  test("createImageLightbox ensures active item and prefetches immediate neighbors", async () => {
    const ensured: string[] = [];
    let closedCount = 0;

    await createRoot(async (dispose) => {
      const lb = createImageLightbox();
      const items = [0, 1, 2, 3].map((i) => ({
        id: `img-${i}`,
        title: `Image ${i}`,
        src: () => `blob:${i}`,
        onEnsure: () => ensured.push(`img-${i}`),
      }));

      lb.openLightbox(items, 1, { onClose: () => { closedCount++; } });
      expect(lb.isOpen()).toBe(true);
      expect(lb.index()).toBe(1);
      expect(ensured).toEqual(["img-1"]);
      await Promise.resolve();
      expect(ensured).toEqual(["img-1", "img-0", "img-2"]);

      lb.setIndex(2);
      await Promise.resolve();
      expect(ensured).toContain("img-3");

      lb.closeLightbox();
      expect(lb.isOpen()).toBe(false);
      expect(closedCount).toBe(1);
      dispose();
    });
  });

  test("useBackNavigation registers image-lightbox above swarm-pane, swarm-inspector, and modal:preview", () => {
    const popped: string[] = [];
    const noop = () => {};
    const layers = projectNavLayers(
      {
        hostsCount: 1,
        hasPairingData: false,
        overlaySidebar: false,
        updating: false,
        sidebarOpen: true,
        historyView: false,
        selectionMode: false,
        renamingId: null,
        editingMsgIdx: null,
        editingQueueId: null,
        swarmPaneOpen: true,
        swarmInspectorOpen: true,
        swarmLightboxOpen: false,
        fullscreenWidget: false,
        showConfigModal: false,
        showNewProjectModal: false,
        folderNavDepth: 0,
        showPairModal: false,
        hasPreviewFile: true,
        showPreviewSlicer: false,
        imageLightboxOpen: true,
        hasChoiceModal: false,
        hasConfirmModal: false,
        modeMenuOpen: false,
        accessMenuOpen: false,
        hostMenuOpen: false,
        newProjectMenuOpen: false,
        addContextOpen: false,
        isMobile: false,
        addContextSubView: "main",
        effortMenuOpen: false,
        modelMenuOpen: false,
        modelFromEffort: false,
        projectMenuOpen: false,
        usageOpen: false,
        hasSessionMenu: false,
        hasProjectMenu: false,
        mentionsOpen: false,
        editMentionsOpen: false,
        slashOpen: false,
      },
      {
        clearPairingData: noop,
        openSidebar: noop,
        closeSidebar: noop,
        closeHistoryView: noop,
        openHistoryView: noop,
        exitSelectionMode: noop,
        cancelRename: noop,
        cancelEditMsg: noop,
        cancelEditQueue: noop,
        closeSwarmPane: () => popped.push("swarm-pane"),
        closeSwarmInspector: () => popped.push("swarm-inspector"),
        closeFullscreenWidget: noop,
        closeSettingsModal: () => true,
        openSettingsModal: () => true,
        closeNewProjectModal: noop,
        stepBackNewProjectFolder: noop,
        closePairModal: noop,
        closePreviewModal: () => popped.push("modal:preview"),
        closePreviewSlicer: noop,
        closeImageLightbox: () => popped.push("image-lightbox"),
        cancelChoiceModal: noop,
        cancelConfirmModal: noop,
        closeModeMenu: noop,
        closeAccessMenu: noop,
        closeHostMenu: noop,
        closeNewProjectMenu: noop,
        closeAddContextMenu: noop,
        setAddContextSubView: noop,
        closeEffortMenu: noop,
        closeModelMenu: noop,
        closeModelAndEffortMenus: noop,
        stepBackModelToEffort: noop,
        closeProjectPickerMenu: noop,
        closeUsageMenu: noop,
        closeSessionContextMenu: noop,
        closeProjectActionsMenu: noop,
        dismissMentions: noop,
        dismissEditMentions: noop,
        dismissSlash: noop,
      },
    );
    expect(layers.map((l) => l.key)).toEqual([
      "swarm-pane",
      "swarm-inspector",
      "modal:preview",
      "image-lightbox",
    ]);
    layers[layers.length - 1]!.pop();
    expect(popped).toEqual(["image-lightbox"]);
  });

  test("createReview routes image attachments to ImageLightbox (pending gallery & loading stored attachments) and keeps non-images in PreviewModal", () => {
    const origCreateUrl = URL.createObjectURL;
    const origRevokeUrl = URL.revokeObjectURL;
    let urlSeq = 0;
    URL.createObjectURL = () => `blob:att/${++urlSeq}`;
    URL.revokeObjectURL = () => {};
    try {
      const sent: DaemonCommand[] = [];
      createRoot((dispose) => {
        const lightbox = createImageLightbox();
        const review = createReview({
          send: (c) => sent.push(c),
          isOpen: () => true,
          getSessionId: () => "s1",
          getHostId: () => "h1",
          isSessionRunning: () => false,
          toast: () => {},
          showConfirm: async () => true,
          isHostOnline: () => true,
          lightbox,
        });

        // 1. Pending images open ImageLightbox with sibling gallery; non-images stay in PreviewModal
        const pendingList = [
          { key: "k1", name: "shot1.png", mime: "image/png", objectUrl: "blob:p1", size: 100 },
          { key: "k2", name: "notes.txt", mime: "text/plain", text: "hello", size: 5 },
          { key: "k3", name: "shot2.webp", mime: "image/webp", objectUrl: "blob:p3", size: 200 },
        ];
        review.previewPending(pendingList[2]!, pendingList);
        expect(lightbox.isOpen()).toBe(true);
        expect(lightbox.items().map((x) => x.title)).toEqual(["shot1.png", "shot2.webp"]);
        expect(lightbox.index()).toBe(1);
        expect(review.previewFile()).toBeNull();

        lightbox.closeLightbox();
        review.previewPending(pendingList[1]!, pendingList);
        expect(lightbox.isOpen()).toBe(false);
        expect(review.previewFile()?.name).toBe("notes.txt");
        review.setPreviewFile(null);

        // 2. Stored user image attachments open ImageLightbox immediately in loading state while get_attachment resolves
        const storedAtts = [
          { id: "a1", name: "ui.png", mime: "image/png", size: 50 },
          { id: "a2", name: "report.md", mime: "text/markdown", size: 20 },
        ];
        review.noteSessionFiles("s1", storedAtts);
        review.openStoredPreview("s1", "a1", storedAtts);
        expect(lightbox.isOpen()).toBe(true);
        expect(lightbox.items()).toHaveLength(1);
        expect(lightbox.items()[0]!.loading?.()).toBe(true);
        expect(lightbox.items()[0]!.src()).toBeUndefined();
        const req = sent.find((c) => c.type === "get_attachment");
        expect(req).toBeDefined();

        review.noteAttachmentData({
          type: "attachment_data",
          requestId: req!.requestId,
          sessionId: "s1",
          attachment: {
            id: "a1",
            name: "ui.png",
            mime: "image/png",
            data: btoa("png-bytes"),
            size: 9,
          },
        } as any);
        expect(lightbox.items()[0]!.loading?.()).toBe(false);
        expect(lightbox.items()[0]!.src()).toBe("blob:att/1");

        dispose();
      });
    } finally {
      URL.createObjectURL = origCreateUrl;
      URL.revokeObjectURL = origRevokeUrl;
    }
  });

  test("ImageLightbox and SwarmLightbox contain zero data-usal and preserve Swarm test hooks", () => {
    const lbSrc = readFileSync(
      path.join(ROOT, "web/src/indirect-code/components/ImageLightbox.tsx"),
      "utf8",
    );
    const swarmLbSrc = readFileSync(
      path.join(ROOT, "web/src/indirect-code/components/swarm/SwarmLightbox.tsx"),
      "utf8",
    );
    expect(lbSrc).not.toMatch(/\bdata-usal\s*=/);
    expect(swarmLbSrc).not.toMatch(/\bdata-usal\s*=/);
    expect(lbSrc).toContain("data-swarm-lightbox");
    expect(lbSrc).toContain("data-lightbox-compare-toggle");
    expect(lbSrc).toContain("data-lightbox-stage");
    expect(lbSrc).toContain("data-lightbox-before-badge");
    expect(lbSrc).toContain("data-lightbox-selected-badge");
    expect(lbSrc).toContain("data-lightbox-set-compare");
    expect(lbSrc).toContain("rc-lightbox-compare-hover");
  });
});

describe("GlobalImageLightbox real Solid client reactivity (P0 self-close regression)", () => {
  let clientMod: {
    createRoot: typeof import("solid-js").createRoot;
    createSignal: typeof import("solid-js").createSignal;
    createEffect: typeof import("solid-js").createEffect;
    createImageLightbox: typeof createImageLightbox;
    createReview: typeof createReview;
  };

  beforeAll(async () => {
    const solidClientPath = path.join(ROOT, "node_modules", "solid-js", "dist", "solid.js");
    const entryPath = path.join(
      ROOT,
      "web",
      "src",
      "indirect-code",
      "__client_lightbox_reactive_entry__.ts",
    );
    const res = await Bun.build({
      entrypoints: [entryPath],
      target: "bun",
      format: "esm",
      plugins: [
        {
          name: "solid-client-lightbox-harness",
          setup(build) {
            build.onResolve({ filter: /__client_lightbox_reactive_entry__\.ts$/ }, () => ({
              path: entryPath,
            }));
            build.onLoad({ filter: /__client_lightbox_reactive_entry__\.ts$/ }, () => ({
              contents: `
                export { createRoot, createSignal, createEffect } from "solid-js";
                export { createImageLightbox } from "./hooks/useImageLightbox";
                export { createReview } from "./hooks/useReview";
              `,
              loader: "ts",
            }));
            build.onResolve({ filter: /^solid-js$/ }, () => ({
              path: solidClientPath,
            }));
          },
        },
      ],
    });
    if (!res.success || res.outputs.length === 0) {
      throw new Error(`Failed to bundle client Solid lightbox harness: ${JSON.stringify(res.logs)}`);
    }
    const js = await res.outputs[0]!.text();
    clientMod = await import(
      `data:text/javascript;base64,${Buffer.from(js, "utf8").toString("base64")}`
    );
  });

  test("opening GlobalImageLightbox stays open across sync + microtask flushes when wired to createReview and closes only on host/session switch", async () => {
    let dispose!: () => void;
    let lightbox!: ReturnType<typeof createImageLightbox>;
    let review!: ReturnType<typeof createReview>;
    let setHostId!: (v: string) => void;
    let setSessionId!: (v: string) => void;
    let closeCalls = 0;

    clientMod.createRoot((d) => {
      dispose = d;
      const [hostId, _setHostId] = clientMod.createSignal("h1");
      const [sessionId, _setSessionId] = clientMod.createSignal("s1");
      setHostId = _setHostId;
      setSessionId = _setSessionId;

      lightbox = clientMod.createImageLightbox();
      review = clientMod.createReview({
        send: () => {},
        isOpen: () => true,
        getSessionId: sessionId,
        getHostId: hostId,
        isSessionRunning: () => false,
        toast: () => {},
        showConfirm: async () => true,
        isHostOnline: () => true,
        lightbox,
      });
    });

    try {
      // Allow initial effects to settle after createRoot
      await Promise.resolve();
      expect(lightbox.isOpen()).toBe(false);

      // 1. Open directly (as ImageReadCard / inline Markdown images do)
      const items = [
        { id: "img-1", title: "Board 1", src: () => "blob:1" },
        { id: "img-2", title: "Board 2", src: () => "blob:2" },
      ];
      lightbox.openLightbox(items, 0, {
        onClose: () => {
          closeCalls++;
        },
      });
      // Must remain open immediately AND across microtask / macrotask flushes!
      expect(lightbox.isOpen()).toBe(true);
      expect(lightbox.items()).toHaveLength(2);
      expect(closeCalls).toBe(0);
      await Promise.resolve();
      expect(lightbox.isOpen()).toBe(true);
      expect(closeCalls).toBe(0);
      await new Promise((r) => setTimeout(r, 0));
      expect(lightbox.isOpen()).toBe(true);
      expect(closeCalls).toBe(0);

      // Stepping gallery index must NOT re-trigger review reset effect
      lightbox.setIndex(1);
      await Promise.resolve();
      expect(lightbox.isOpen()).toBe(true);
      expect(lightbox.index()).toBe(1);
      expect(closeCalls).toBe(0);

      // 2. Real session switch MUST close the lightbox cleanly
      setSessionId("s2");
      await Promise.resolve();
      expect(lightbox.isOpen()).toBe(false);
      expect(closeCalls).toBe(1);

      // 3. Open via review.previewPending on s2, verify stays open, then real host switch closes it
      review.previewPending({
        key: "p1",
        name: "shot.png",
        mime: "image/png",
        objectUrl: "blob:pending-1",
        size: 123,
      });
      expect(lightbox.isOpen()).toBe(true);
      await Promise.resolve();
      expect(lightbox.isOpen()).toBe(true);

      setHostId("h2");
      await Promise.resolve();
      expect(lightbox.isOpen()).toBe(false);
    } finally {
      dispose();
    }
  });

  test("createImageLightbox imperative methods never subscribe an enclosing createEffect to lightbox signals", async () => {
    let dispose!: () => void;
    let lightbox!: ReturnType<typeof createImageLightbox>;
    let setTick!: (v: number) => void;
    let effectRuns = 0;

    clientMod.createRoot((d) => {
      dispose = d;
      const [tick, _setTick] = clientMod.createSignal(0);
      setTick = _setTick;
      lightbox = clientMod.createImageLightbox();

      clientMod.createEffect(() => {
        void tick();
        effectRuns++;
        lightbox.closeLightbox();
      });
    });

    try {
      await Promise.resolve();
      expect(effectRuns).toBe(1);

      lightbox.openLightbox(
        [
          { id: "a", title: "A", src: () => "blob:a" },
          { id: "b", title: "B", src: () => "blob:b" },
        ],
        0,
      );
      await Promise.resolve();
      expect(effectRuns).toBe(1);
      expect(lightbox.isOpen()).toBe(true);

      lightbox.setIndex(1);
      await Promise.resolve();
      expect(effectRuns).toBe(1);
      expect(lightbox.isOpen()).toBe(true);

      // Explicit tracked dependency update re-runs effect and closes lightbox
      setTick(1);
      await Promise.resolve();
      expect(effectRuns).toBe(2);
      expect(lightbox.isOpen()).toBe(false);
    } finally {
      dispose();
    }
  });
});
