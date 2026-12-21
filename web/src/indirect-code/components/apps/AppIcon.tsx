import { createEffect, createMemo, createUniqueId, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import type { AppCategory, AppRecord } from "../../types";

const SVG_NS = "http://www.w3.org/2000/svg";

const ALLOWED_SVG_TAGS = new Set([
  "svg",
  "g",
  "defs",
  "lineargradient",
  "radialgradient",
  "stop",
  "clippath",
  "mask",
  "filter",
  "fegaussianblur",
  "feoffset",
  "femerge",
  "femergenode",
  "fedropshadow",
  "fecolormatrix",
  "feblend",
  "fecomposite",
  "feflood",
  "path",
  "circle",
  "ellipse",
  "rect",
  "polygon",
  "polyline",
  "line",
  "symbol",
  "use",
  "text",
  "tspan",
]);

const ALLOWED_SVG_ATTRS = new Set([
  "id",
  "viewbox",
  "preserveaspectratio",
  "xmlns",
  "fill",
  "fill-opacity",
  "fill-rule",
  "stroke",
  "stroke-width",
  "stroke-linecap",
  "stroke-linejoin",
  "stroke-miterlimit",
  "stroke-dasharray",
  "stroke-dashoffset",
  "stroke-opacity",
  "opacity",
  "transform",
  "d",
  "cx",
  "cy",
  "r",
  "rx",
  "ry",
  "x",
  "y",
  "x1",
  "y1",
  "x2",
  "y2",
  "width",
  "height",
  "points",
  "offset",
  "stop-color",
  "stop-opacity",
  "gradientunits",
  "gradienttransform",
  "spreadmethod",
  "fx",
  "fy",
  "fr",
  "clip-path",
  "clip-rule",
  "clippathunits",
  "mask",
  "maskunits",
  "maskcontentunits",
  "filter",
  "filterunits",
  "primitiveunits",
  "stddeviation",
  "dx",
  "dy",
  "in",
  "in2",
  "result",
  "mode",
  "operator",
  "k1",
  "k2",
  "k3",
  "k4",
  "values",
  "type",
  "flood-color",
  "flood-opacity",
  "color-interpolation-filters",
  "href",
  "xlink:href",
  "font-family",
  "font-size",
  "font-weight",
  "text-anchor",
  "dominant-baseline",
  "letter-spacing",
]);

const UNSAFE_VALUE_RE = /(?:javascript:|vbscript:|data:|https?:|\/\/|expression\s*\(|@import)/i;
const ID_TOKEN_RE = /^[A-Za-z0-9_.-]+$/;
const LOCAL_FRAGMENT_RE = /^#([A-Za-z0-9_.-]+)$/;
const URL_START_RE = /url\s*\(/i;
const URL_TOKEN_RE = /url\s*\([^)]*\)/gi;
const STRICT_LOCAL_URL_RE = /^url\(\s*['"]?#([A-Za-z0-9_.-]+)['"]?\s*\)$/i;
const EMOJI_RE = /[\p{Extended_Pictographic}\u{FE0E}\u{FE0F}\u{200D}]/gu;
const VIEWBOX_RE = /^-?\d+(?:\.\d+)?[\s,]+-?\d+(?:\.\d+)?[\s,]+\d+(?:\.\d+)?[\s,]+\d+(?:\.\d+)?$/;

function sanitizeUrlRefs(val: string, idMap: Map<string, string>): string | null {
  if (!URL_START_RE.test(val)) return val;
  let valid = true;
  let matchedCount = 0;
  const remapped = val.replace(URL_TOKEN_RE, (token) => {
    matchedCount++;
    const m = STRICT_LOCAL_URL_RE.exec(token);
    if (!m) {
      valid = false;
      return "";
    }
    const rawId = m[1]!;
    const mapped = idMap.get(rawId);
    if (!mapped) {
      valid = false;
      return "";
    }
    return `url(#${mapped})`;
  });
  if (!valid || matchedCount === 0) return null;
  const stripped = val.replace(URL_TOKEN_RE, "");
  if (URL_START_RE.test(stripped)) return null;
  return remapped;
}

function sanitizeSvgToElement(rawSvg: string, scopePrefix: string): SVGSVGElement | null {
  const trimmed = rawSvg.trim();
  if (!trimmed || trimmed.length > 64_000 || typeof DOMParser === "undefined") return null;

  let doc: Document;
  try {
    doc = new DOMParser().parseFromString(trimmed, "image/svg+xml");
  } catch {
    return null;
  }
  if (doc.querySelector("parsererror")) return null;
  const root = doc.documentElement;
  if (!root || root.localName.toLowerCase() !== "svg") return null;

  const idMap = new Map<string, string>();
  const collectIds = (el: Element) => {
    const id = el.getAttribute("id")?.trim();
    if (id && ID_TOKEN_RE.test(id) && !idMap.has(id)) {
      idMap.set(id, `${scopePrefix}-${id}`);
    }
    for (let i = 0; i < el.children.length; i++) {
      collectIds(el.children[i]!);
    }
  };
  collectIds(root);

  const cloneClean = (src: Element, depth: number): Element | null => {
    if (depth > 24) return null;
    const tag = src.localName.toLowerCase();
    if (!ALLOWED_SVG_TAGS.has(tag)) return null;

    const dst = document.createElementNS(SVG_NS, src.localName);
    for (let i = 0; i < src.attributes.length; i++) {
      const attr = src.attributes[i]!;
      const lowerName = attr.name.toLowerCase();
      if (lowerName.startsWith("on") || lowerName === "style") continue;
      if (!ALLOWED_SVG_ATTRS.has(lowerName)) continue;

      const rawVal = attr.value.trim();
      if (!rawVal || UNSAFE_VALUE_RE.test(rawVal)) continue;

      if (lowerName === "href" || lowerName === "xlink:href") {
        const m = LOCAL_FRAGMENT_RE.exec(rawVal);
        if (!m) continue;
        const mapped = idMap.get(m[1]!);
        if (!mapped) continue;
        dst.setAttribute("href", `#${mapped}`);
        continue;
      }

      if (lowerName === "id") {
        const mapped = idMap.get(rawVal);
        if (mapped) dst.setAttribute("id", mapped);
        continue;
      }

      if (lowerName === "viewbox") {
        if (VIEWBOX_RE.test(rawVal)) dst.setAttribute("viewBox", rawVal);
        continue;
      }

      if (lowerName === "xmlns") continue;

      const cleaned = sanitizeUrlRefs(rawVal, idMap);
      if (cleaned === null) continue;
      dst.setAttribute(attr.name, cleaned);
    }

    if (tag === "text" || tag === "tspan") {
      for (let i = 0; i < src.childNodes.length; i++) {
        const child = src.childNodes[i]!;
        if (child.nodeType === Node.TEXT_NODE) {
          const cleanedText = (child.textContent ?? "").replace(EMOJI_RE, "");
          if (cleanedText) dst.appendChild(document.createTextNode(cleanedText));
        } else if (child.nodeType === Node.ELEMENT_NODE) {
          const cleanChild = cloneClean(child as Element, depth + 1);
          if (cleanChild) dst.appendChild(cleanChild);
        }
      }
    } else {
      for (let i = 0; i < src.children.length; i++) {
        const cleanChild = cloneClean(src.children[i]!, depth + 1);
        if (cleanChild) dst.appendChild(cleanChild);
      }
    }
    return dst;
  };

  const cleanRoot = cloneClean(root, 0);
  if (!cleanRoot || cleanRoot.localName.toLowerCase() !== "svg") return null;
  if (!cleanRoot.getAttribute("viewBox")) {
    cleanRoot.setAttribute("viewBox", "0 0 128 128");
  }
  cleanRoot.setAttribute("width", "100%");
  cleanRoot.setAttribute("height", "100%");
  cleanRoot.setAttribute("aria-hidden", "true");
  cleanRoot.setAttribute("focusable", "false");
  return cleanRoot as SVGSVGElement;
}

function categoryIconName(category?: AppCategory): string {
  switch (category) {
    case "games":
      return "iconoven:gamepad";
    case "dashboards":
      return "iconoven:layout-dashboard";
    case "productivity":
      return "iconoven:clipboard-check";
    case "ai":
      return "iconoven:sparkles";
    case "utilities":
      return "iconoven:sliders";
    case "media":
      return "iconoven:film";
    default:
      return "iconoven:grid";
  }
}

function categoryTone(category?: AppCategory): "accent" | "violet" | "sky" | "amber" | "green" {
  switch (category) {
    case "games":
      return "violet";
    case "dashboards":
      return "sky";
    case "ai":
      return "amber";
    case "utilities":
      return "green";
    case "media":
      return "violet";
    default:
      return "accent";
  }
}

function safeIconovenName(raw?: string, category?: AppCategory): string {
  if (raw && raw.startsWith("iconoven:") && /^iconoven:[a-z0-9-]+$/i.test(raw)) {
    return raw;
  }
  return categoryIconName(category);
}

const SIZE_MAP = {
  sm: { box: "w-7 h-7", icon: 14 },
  md: { box: "w-11 h-11", icon: 20 },
  lg: { box: "w-14 h-14", icon: 26 },
  xl: { box: "w-[72px] h-[72px]", icon: 32 },
} as const;

export function AppIcon(props: {
  app?: Pick<AppRecord, "name" | "category" | "icon" | "iconSvg" | "accent"> | null;
  icon?: string;
  iconSvg?: string;
  size?: "sm" | "md" | "lg" | "xl";
  class?: string;
}) {
  const uid = createUniqueId();
  let svgHostEl: HTMLSpanElement | undefined;

  const sizeKey = () => props.size ?? "md";
  const rawSvg = () => props.iconSvg ?? props.app?.iconSvg ?? "";
  const sanitizedSvg = createMemo(() => {
    const raw = rawSvg();
    if (!raw) return null;
    return sanitizeSvgToElement(raw, `app-icon-${uid}`);
  });
  const fallbackIcon = () =>
    safeIconovenName(props.icon ?? props.app?.icon, props.app?.category);
  const tone = () => categoryTone(props.app?.category);

  createEffect(() => {
    const svgEl = sanitizedSvg();
    if (!svgHostEl) return;
    if (svgEl) {
      svgHostEl.replaceChildren(svgEl.cloneNode(true));
    } else {
      svgHostEl.replaceChildren();
    }
  });

  return (
    <span
      aria-hidden="true"
      data-tone={sanitizedSvg() ? undefined : tone()}
      data-custom-svg={sanitizedSvg() ? "true" : undefined}
      class={`rc-app-squircle ${SIZE_MAP[sizeKey()].box} ${props.class ?? ""}`}
    >
      <Show
        when={sanitizedSvg()}
        fallback={
          <Iconify
            icon={fallbackIcon()}
            size={SIZE_MAP[sizeKey()].icon}
            class="shrink-0"
          />
        }
      >
        <span
          ref={(el) => {
            svgHostEl = el;
            const current = sanitizedSvg();
            if (current) el.replaceChildren(current.cloneNode(true));
          }}
          class="block h-full w-full"
        />
      </Show>
    </span>
  );
}
