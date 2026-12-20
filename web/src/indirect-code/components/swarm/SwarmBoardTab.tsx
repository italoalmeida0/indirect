import { createEffect, createMemo, createSignal, For, onCleanup, Show, untrack, useContext, type JSX } from "solid-js";
import { isServer } from "solid-js/web";
import { Icon as Iconify } from "../../../components/icon";
import { press } from "../../../ds/motion/press";
import { SwarmCtx } from "../../ctx";
import type { SwarmBoardMessage, SwarmScreenshotRef } from "../../types";
import {
  arrayShallowEqual,
  authorToneVar,
  buildSwarmMentionUniverse,
  classifyBoardMessage,
  formatBoardTimestamp,
  formatBoardTimestampFull,
  isValidSwarmMention,
  parseBoardMessageBody,
  swarmMemberStatusMeta,
  swarmMentionUniverseEqual,
  type ClassifiedBoardKind,
  type SwarmMentionUniverse,
} from "../../utils/swarmTools";
import { FloatMenu } from "../FloatMenu";
import { NeuralMatrixLoader } from "../LiveIndicators";
import { StreamingMarkdown } from "../StreamingMarkdown";
import { createSwarmAntSvgElement, SwarmAntAvatar, type SwarmAntState } from "./SwarmAntAvatar";

type BoardKindFilter = "all" | "brief" | "done" | "stall";

const KIND_FILTERS: readonly { id: BoardKindFilter; label: string }[] = [
  { id: "all", label: "All" },
  { id: "brief", label: "Briefs" },
  { id: "done", label: "Done" },
  { id: "stall", label: "Stalls" },
];

function shotBasename(rawPath: string): string {
  const parts = (rawPath || "").replace(/\\/g, "/").split("/").filter(Boolean);
  return parts[parts.length - 1] || rawPath || "Screenshot";
}

function normShotPath(p: string): string {
  return (p || "").trim().replace(/\\/g, "/").toLowerCase();
}

const BOARD_TOKEN_RE =
  /((?:^|[^A-Za-z0-9_.-])@#?[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}(?![A-Za-z0-9_-]|\/)|(?:^|[^A-Za-z0-9_@])#[1-9]\d{0,5}(?![A-Za-z0-9_]))/g;

function extractReferencedSeqs(text: string): number[] {
  if (!text || !text.includes("#")) return [];
  const re = /#([1-9]\d{0,5})(?![A-Za-z0-9_])/g;
  const set = new Set<number>();
  let m: RegExpExecArray | null;
  while ((m = re.exec(text)) !== null) {
    const n = Number(m[1]);
    if (Number.isSafeInteger(n) && n > 0) set.add(n);
  }
  return Array.from(set).sort((a, b) => a - b);
}

function highestValidReferencedSeq(seqs: readonly number[], rawHeadSeq: number): number {
  const maxSeq = Number.isSafeInteger(rawHeadSeq) && rawHeadSeq > 0 ? rawHeadSeq : 0;
  if (seqs.length === 0 || maxSeq <= 0) return 0;
  let highest = 0;
  for (const n of seqs) {
    if (n <= maxSeq) highest = n;
    else break;
  }
  return highest;
}

/**
 * Renders board message text with interactive `@mention` pills (restricted to the
 * real Swarm roster / shard prefixes / `@all` / real channels, never `/`-suffixed
 * scoped paths) and `#seq` jump buttons (bounded to `1 <= seq <= headSeq`).
 */
export function renderBoardText(
  text: string,
  onClickMention: (mention: string) => void,
  onClickSeq: (seq: number) => void,
  mentionUniverse: SwarmMentionUniverse,
  headSeq: number,
): JSX.Element {
  if (!text) return "";
  const maxSeq = Number.isSafeInteger(headSeq) && headSeq > 0 ? headSeq : 0;
  const tokenRe = new RegExp(BOARD_TOKEN_RE.source, "g");
  const parts: JSX.Element[] = [];
  let last = 0;
  let match: RegExpExecArray | null;
  while ((match = tokenRe.exec(text)) !== null) {
    const raw = match[1]!;
    const leadChar = raw.startsWith("@") || raw.startsWith("#") ? "" : raw[0]!;
    const token = leadChar ? raw.slice(1) : raw;
    const tokenStart = match.index + leadChar.length;
    const tokenEnd = match.index + raw.length;
    const nextChar = text[tokenEnd] || "";
    const followedByPunct = /^[,.;:!?)]$/.test(nextChar);
    if (token.startsWith("@")) {
      if (nextChar === "/" || !isValidSwarmMention(token, mentionUniverse)) {
        continue;
      }
      if (tokenStart > last) {
        parts.push(text.slice(last, tokenStart));
      }
      const target = token.slice(1);
      const isChannel = token.startsWith("@#");
      const isAll = target.toLowerCase() === "all";
      const showAnt = !isChannel && !isAll;
      parts.push(
        <button
          type="button"
          data-swarm-mention-pill={token}
          data-rc-tip={isChannel ? `Filter channel ${target}` : `Filter by ${target}`}
          onClick={(e) => {
            e.stopPropagation();
            onClickMention(token);
          }}
          class={
            showAnt
              ? "inline-flex items-center gap-0.5 rounded-inner border border-border-subtle bg-surface-subtle pl-0.5 pr-1 py-0 font-mono text-2xs font-medium hover:border-border-strong transition-colors cursor-pointer align-middle"
              : "inline rounded-inner border border-border-subtle bg-surface-subtle px-1 py-0 font-mono text-2xs font-medium hover:border-border-strong transition-colors cursor-pointer align-baseline"
          }
          style={{ color: `var(${authorToneVar(target.replace(/^#/, ""))})` }}
        >
          {showAnt ? <SwarmAntAvatar name={target} state="idle" variant="inline" size="xs" /> : null}
          <span>{token}</span>
        </button>,
      );
      last = tokenEnd;
    } else if (token.startsWith("#")) {
      const seqNum = Number(token.slice(1));
      if (!Number.isSafeInteger(seqNum) || seqNum < 1 || seqNum > maxSeq) {
        continue;
      }
      if (tokenStart > last) {
        parts.push(text.slice(last, tokenStart));
      }
      parts.push(
        <button
          type="button"
          data-swarm-seq-jump={seqNum}
          data-rc-tip={`Jump to #${seqNum}`}
          onClick={(e) => {
            e.stopPropagation();
            onClickSeq(seqNum);
          }}
          class={`inline rounded-inner border border-accent/20 bg-accent-subtle ${
            followedByPunct ? "px-0.5" : "px-1"
          } py-0 font-mono text-2xs font-medium text-accent hover:underline cursor-pointer tabular-nums align-baseline`}
        >
          {token}
        </button>,
      );
      last = tokenEnd;
    }
  }
  if (parts.length === 0) return text;
  if (last < text.length) parts.push(text.slice(last));
  return parts;
}

/**
 * Decorates rendered `<StreamingMarkdown basic>` DOM text nodes with real-roster
 * `@mention` pills and bounded `1 <= seq <= headSeq` `#seq` jump pills while
 * leaving code blocks, inline code, links, buttons, and bogus `@tokens` untouched.
 */
export function decorateBoardMarkdownDom(
  root: HTMLElement,
  mentionUniverse: SwarmMentionUniverse | undefined,
  headSeq: number,
  opts?: { interactiveMentions?: boolean; interactiveSeqs?: boolean },
): void {
  if (typeof document === "undefined") return;

  // Idempotently restore any previous inline decorations so roster/headSeq updates stay exact.
  const existing = root.querySelectorAll<HTMLElement>("[data-swarm-md-token]");
  if (existing.length > 0) {
    const touchedParents = new Set<Node>();
    for (const el of existing) {
      const raw = el.getAttribute("data-swarm-md-token") ?? el.textContent ?? "";
      const parent = el.parentNode;
      if (parent) {
        parent.replaceChild(document.createTextNode(raw), el);
        touchedParents.add(parent);
      }
    }
    for (const parent of touchedParents) parent.normalize();
  }

  const maxSeq = Number.isSafeInteger(headSeq) && headSeq > 0 ? headSeq : 0;
  if (!mentionUniverse && maxSeq <= 0) return;

  const textNodes: Text[] = [];
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
  let cur: Node | null;
  while ((cur = walker.nextNode()) !== null) {
    const txt = cur as Text;
    const val = txt.nodeValue || "";
    if (!val || (!val.includes("@") && !val.includes("#"))) continue;
    const parentEl = txt.parentElement;
    if (!parentEl || parentEl.closest("code, pre, a, button, svg, [data-swarm-md-token]")) {
      continue;
    }
    textNodes.push(txt);
  }

  for (const txt of textNodes) {
    const text = txt.nodeValue || "";
    const tokenRe = new RegExp(BOARD_TOKEN_RE.source, "g");
    let last = 0;
    let match: RegExpExecArray | null;
    let frag: DocumentFragment | null = null;

    while ((match = tokenRe.exec(text)) !== null) {
      const raw = match[1]!;
      const leadChar = raw.startsWith("@") || raw.startsWith("#") ? "" : raw[0]!;
      const token = leadChar ? raw.slice(1) : raw;
      const tokenStart = match.index + leadChar.length;
      const tokenEnd = match.index + raw.length;
      const nextChar = text[tokenEnd] || "";
      const followedByPunct = /^[,.;:!?)]$/.test(nextChar);

      if (token.startsWith("@")) {
        if (!mentionUniverse || nextChar === "/" || !isValidSwarmMention(token, mentionUniverse)) {
          continue;
        }
        if (!frag) frag = document.createDocumentFragment();
        if (tokenStart > last) frag.appendChild(document.createTextNode(text.slice(last, tokenStart)));

        const target = token.slice(1);
        const isChannel = token.startsWith("@#");
        const isAll = target.toLowerCase() === "all";
        const showAnt = !isChannel && !isAll;
        const interactive = Boolean(opts?.interactiveMentions);
        const el = document.createElement(interactive ? "button" : "span");
        if (interactive) (el as HTMLButtonElement).type = "button";
        el.setAttribute("data-swarm-md-token", token);
        el.setAttribute("data-swarm-mention-pill", token);
        if (interactive) {
          el.setAttribute("data-rc-tip", isChannel ? `Filter channel ${target}` : `Filter by ${target}`);
        }
        el.className = showAnt
          ? `inline-flex items-center gap-0.5 rounded-inner border border-border-subtle bg-surface-subtle pl-0.5 pr-1 py-0 font-mono text-2xs font-medium align-middle${
              interactive ? " hover:border-border-strong transition-colors cursor-pointer" : ""
            }`
          : `inline rounded-inner border border-border-subtle bg-surface-subtle px-1 py-0 font-mono text-2xs font-medium align-baseline${
              interactive ? " hover:border-border-strong transition-colors cursor-pointer" : ""
            }`;
        el.style.color = `var(${authorToneVar(target.replace(/^#/, ""))})`;
        if (showAnt) {
          el.appendChild(createSwarmAntSvgElement({ name: target, state: "idle", size: 16 }));
        }
        const lbl = document.createElement("span");
        lbl.textContent = token;
        el.appendChild(lbl);
        frag.appendChild(el);
        last = tokenEnd;
      } else if (token.startsWith("#")) {
        const seqNum = Number(token.slice(1));
        if (!Number.isSafeInteger(seqNum) || seqNum < 1 || seqNum > maxSeq) {
          continue;
        }
        if (!frag) frag = document.createDocumentFragment();
        if (tokenStart > last) frag.appendChild(document.createTextNode(text.slice(last, tokenStart)));

        const interactive = Boolean(opts?.interactiveSeqs);
        const el = document.createElement(interactive ? "button" : "span");
        if (interactive) (el as HTMLButtonElement).type = "button";
        el.setAttribute("data-swarm-md-token", token);
        el.setAttribute("data-swarm-seq-jump", String(seqNum));
        if (interactive) el.setAttribute("data-rc-tip", `Jump to #${seqNum}`);
        el.className = `inline rounded-inner border border-accent/20 bg-accent-subtle ${
          followedByPunct ? "px-0.5" : "px-1"
        } py-0 font-mono text-2xs font-medium text-accent tabular-nums align-baseline${
          interactive ? " hover:underline cursor-pointer" : ""
        }`;
        el.textContent = token;
        frag.appendChild(el);
        last = tokenEnd;
      }
    }

    if (frag) {
      if (last < text.length) frag.appendChild(document.createTextNode(text.slice(last)));
      txt.parentNode?.replaceChild(frag, txt);
    }
  }
}

export function SwarmMarkdownBody(props: {
  text: string;
  mentionUniverse?: SwarmMentionUniverse;
  headSeq?: number;
  onClickMention?: (mention: string) => void;
  onClickSeq?: (seq: number) => void;
  class?: string;
  noNestedScroll?: boolean;
}) {
  if (isServer) {
    return (
      <Show
        when={props.mentionUniverse}
        fallback={
          <StreamingMarkdown
            compact
            streaming={false}
            active={true}
            noNestedScroll={props.noNestedScroll}
            class={props.class}
          >
            {props.text}
          </StreamingMarkdown>
        }
      >
        {(universe) => (
          <div class={props.class}>
            {renderBoardText(
              props.text,
              props.onClickMention ?? (() => {}),
              props.onClickSeq ?? (() => {}),
              universe(),
              props.headSeq ?? 0,
            )}
          </div>
        )}
      </Show>
    );
  }

  let wrapEl: HTMLDivElement | undefined;
  let obs: MutationObserver | undefined;
  let applying = false;

  const observeWrap = () => {
    if (obs && wrapEl) {
      obs.observe(wrapEl, { childList: true, subtree: true, characterData: true });
    }
  };

  const hasAt = createMemo(() => props.text.includes("@"));
  const knownMembers = createMemo(() => {
    if (!hasAt()) return "";
    const u = props.mentionUniverse;
    return u ? Array.from(u.members).sort().join("\0") : "";
  });
  const knownGroups = createMemo(() => {
    if (!hasAt()) return "";
    const u = props.mentionUniverse;
    return u ? Array.from(u.groupPrefixes).sort().join("\0") : "";
  });
  const knownChannels = createMemo(() => {
    if (!hasAt()) return "";
    const u = props.mentionUniverse;
    return u ? Array.from(u.channels).sort().join("\0") : "";
  });
  const referencedSeqs = createMemo(() => extractReferencedSeqs(props.text));
  const effectiveHeadSeq = createMemo(() =>
    highestValidReferencedSeq(referencedSeqs(), props.headSeq ?? 0),
  );
  const interactiveMentions = createMemo(() => Boolean(props.onClickMention));
  const interactiveSeqs = createMemo(() => Boolean(props.onClickSeq));

  const syncDecorations = () => {
    if (!wrapEl || applying) return;
    applying = true;
    obs?.disconnect();
    try {
      decorateBoardMarkdownDom(
        wrapEl,
        untrack(() => props.mentionUniverse),
        untrack(effectiveHeadSeq),
        {
          interactiveMentions: untrack(interactiveMentions),
          interactiveSeqs: untrack(interactiveSeqs),
        },
      );
    } finally {
      observeWrap();
      applying = false;
    }
  };

  createEffect(() => {
    void props.text;
    void knownMembers();
    void knownGroups();
    void knownChannels();
    void effectiveHeadSeq();
    void interactiveMentions();
    void interactiveSeqs();
    let cancelled = false;
    onCleanup(() => {
      cancelled = true;
    });
    syncDecorations();
    queueMicrotask(() => {
      if (!cancelled) syncDecorations();
    });
  });

  const handleClick = (e: MouseEvent) => {
    const target = e.target as Element | null;
    if (!target) return;
    if (props.onClickMention) {
      const mentionEl = target.closest<HTMLElement>("[data-swarm-mention-pill]");
      const token = mentionEl?.getAttribute("data-swarm-mention-pill");
      if (token) {
        e.stopPropagation();
        props.onClickMention(token);
        return;
      }
    }
    if (props.onClickSeq) {
      const seqEl = target.closest<HTMLElement>("[data-swarm-seq-jump]");
      const seqAttr = seqEl?.getAttribute("data-swarm-seq-jump");
      if (seqAttr) {
        const seqNum = Number(seqAttr);
        if (Number.isSafeInteger(seqNum) && seqNum > 0) {
          e.stopPropagation();
          props.onClickSeq(seqNum);
        }
      }
    }
  };

  return (
    <div
      ref={(el) => {
        wrapEl = el;
        if (typeof MutationObserver !== "undefined") {
          obs = new MutationObserver(() => {
            if (!applying) syncDecorations();
          });
          onCleanup(() => {
            obs?.disconnect();
            obs = undefined;
          });
        }
        syncDecorations();
      }}
      onClick={handleClick}
      class="min-w-0"
    >
      <StreamingMarkdown
        compact
        streaming={false}
        active={true}
        noNestedScroll={props.noNestedScroll}
        class={props.class}
      >
        {props.text}
      </StreamingMarkdown>
    </div>
  );
}

function controlRowText(msg: SwarmBoardMessage): string {
  const c = msg.control;
  if (!c) return msg.text || "Channel updated";
  const memberList = c.members && c.members.length > 0 ? c.members.join(", ") : "";
  switch (c.op) {
    case "create":
      return `created #${c.channel}${c.topic ? ` — ${c.topic}` : ""}${memberList ? ` (${memberList})` : ""}`;
    case "archive":
      return `archived #${c.channel}`;
    case "subscribe":
      return memberList
        ? `subscribed ${memberList} to #${c.channel}`
        : `subscribed to #${c.channel}`;
    case "unsubscribe":
      return memberList
        ? `unsubscribed ${memberList} from #${c.channel}`
        : `unsubscribed from #${c.channel}`;
    case "join":
      return `joined #${c.channel}`;
    case "leave":
      return `left #${c.channel}`;
    case "topic":
      return `updated #${c.channel} topic${typeof c.next === "string" && c.next ? ` to “${c.next}”` : ""}`;
    default:
      return msg.text || `${c.op} #${c.channel}`;
  }
}

function BoardMessageCard(props: {
  msg: SwarmBoardMessage;
  antState: SwarmAntState;
  isHighlighted: boolean;
  showUnreadDivider: boolean;
  unreadDividerSeq: number | null;
  mentionUniverse: SwarmMentionUniverse;
  headSeq: () => number;
  screenshots: readonly SwarmScreenshotRef[];
  onToggleAuthor: (agent: string) => void;
  onClickMention: (mention: string) => void;
  onClickSeq: (seq: number) => void;
  onOpenLightbox: (index: number) => void;
}) {
  const kind = createMemo(() => classifyBoardMessage(props.msg));
  const toneVar = () => authorToneVar(props.msg.agent);
  const parsed = createMemo(() => parseBoardMessageBody(props.msg.text, kind()));
  const referencedSeqs = createMemo(() => extractReferencedSeqs(parsed().text));
  const effectiveHeadSeq = createMemo(() =>
    highestValidReferencedSeq(referencedSeqs(), props.headSeq()),
  );
  const [bodyExpanded, setBodyExpanded] = createSignal(false);
  const isLongBody = createMemo(() => {
    const t = parsed().text;
    return t.length > 420 || t.split("\n").length > 9;
  });

  const resolveLightboxIndex = (shotPath: string, shotCaption: string): number => {
    const list = props.screenshots;
    const targetNorm = normShotPath(shotPath);
    const byPath = list.findIndex((s) => normShotPath(s.path) === targetNorm);
    if (byPath >= 0) return byPath;
    if (shotCaption) {
      const bySeqCap = list.findIndex(
        (s) => s.seq === props.msg.seq && (s.caption || "").trim() === shotCaption.trim(),
      );
      if (bySeqCap >= 0) return bySeqCap;
    }
    return list.findIndex((s) => s.seq === props.msg.seq);
  };

  return (
    <>
      <Show when={props.showUnreadDivider}>
        <div
          data-swarm-unread-divider
          class="flex items-center gap-2 py-1 text-2xs font-medium text-accent"
        >
          <span class="h-px flex-1 bg-accent/35" aria-hidden="true" />
          <span class="tabular-nums">New since #{props.unreadDividerSeq}</span>
          <span class="h-px flex-1 bg-accent/35" aria-hidden="true" />
        </div>
      </Show>

      <Show
        when={kind() !== "control"}
        fallback={
          <div
            data-board-seq={props.msg.seq}
            data-msg-kind="control"
            class="flex items-center gap-2 px-2 py-1 text-2xs text-fg-muted"
          >
            <span class="font-mono tabular-nums">#{props.msg.seq}</span>
            <SwarmAntAvatar
              name={props.msg.agent}
              state={props.antState}
              variant="inline"
              size="xs"
            />
            <span class="font-medium text-fg-secondary">{props.msg.agent}</span>
            <span class="truncate flex-1">{controlRowText(props.msg)}</span>
            <Show when={props.msg.time}>
              <span
                data-board-msg-time
                data-rc-tip={formatBoardTimestampFull(props.msg.time)}
                class="tabular-nums shrink-0"
              >
                {formatBoardTimestamp(props.msg.time)}
              </span>
            </Show>
          </div>
        }
      >
        <article
          data-board-seq={props.msg.seq}
          data-msg-kind={kind()}
          data-highlighted={props.isHighlighted ? "true" : undefined}
          class="rc-swarm-board-msg px-3 py-2.5 space-y-1.5 min-w-0"
        >
          <header class="flex items-center gap-1.5 flex-wrap min-w-0">
            <span class="inline-flex items-center rounded-inner border border-border-subtle bg-surface-subtle px-1.5 py-px font-mono text-2xs font-medium text-fg-secondary tabular-nums shrink-0">
              #{props.msg.seq}
            </span>
            <SwarmAntAvatar
              name={props.msg.agent}
              state={props.antState}
              variant="tile"
              size="sm"
            />
            <button
              type="button"
              data-rc-tip={`Filter messages by ${props.msg.agent}`}
              onClick={() => props.onToggleAuthor(props.msg.agent)}
              class="text-xs font-medium hover:underline truncate max-w-36 cursor-pointer"
              style={{ color: `var(${toneVar()})` }}
            >
              {props.msg.agent}
            </button>
            <Show when={props.msg.channel && props.msg.channel !== "main"}>
              <span class="inline-flex items-center rounded-inner border border-border-subtle bg-surface-muted px-1.5 py-px font-mono text-2xs text-fg-muted shrink-0">
                #{props.msg.channel}
              </span>
            </Show>
            <Show when={kind() === "brief"}>
              <span class="rounded-inner bg-accent-subtle px-1.5 py-px text-2xs font-medium text-accent shrink-0">
                Brief
              </span>
            </Show>
            <Show when={kind() === "done"}>
              <span class="rounded-inner bg-success-subtle px-1.5 py-px text-2xs font-medium text-success shrink-0">
                Done
              </span>
            </Show>
            <Show when={kind() === "stall"}>
              <span class="rounded-inner bg-warning-subtle px-1.5 py-px text-2xs font-medium text-warning shrink-0">
                Stall
              </span>
            </Show>
            <Show when={props.msg.time}>
              <span
                data-board-msg-time
                data-rc-tip={formatBoardTimestampFull(props.msg.time)}
                class="ml-auto font-mono text-2xs text-fg-muted tabular-nums shrink-0"
              >
                {formatBoardTimestamp(props.msg.time)}
              </span>
            </Show>
          </header>
          <Show when={parsed().text}>
            <div class="space-y-1 min-w-0">
              <div
                data-board-msg-body
                class={`rc-markdown text-xs text-fg-secondary leading-relaxed [overflow-wrap:anywhere] break-words ${
                  isLongBody() && !bodyExpanded()
                    ? "max-h-64 overflow-y-auto overscroll-contain pr-1"
                    : ""
                }`}
              >
                <SwarmMarkdownBody
                  text={parsed().text}
                  mentionUniverse={props.mentionUniverse}
                  headSeq={effectiveHeadSeq()}
                  onClickMention={props.onClickMention}
                  onClickSeq={props.onClickSeq}
                  class="text-xs leading-relaxed"
                />
              </div>
              <Show when={isLongBody()}>
                <button
                  type="button"
                  data-board-msg-expand
                  aria-expanded={bodyExpanded()}
                  onClick={() => setBodyExpanded((v) => !v)}
                  class="inline-flex items-center gap-1 text-2xs font-medium text-fg-muted hover:text-fg transition-colors cursor-pointer"
                >
                  <Iconify
                    icon={bodyExpanded() ? "iconoven:chevron-up" : "iconoven:chevron-down"}
                    size={11}
                    class="shrink-0"
                  />
                  <span>{bodyExpanded() ? "Collapse post" : "Expand full post"}</span>
                </button>
              </Show>
            </div>
          </Show>
          <Show when={parsed().screenshots.length > 0}>
            <div class="flex flex-wrap items-center gap-1.5 pt-0.5">
              <For each={parsed().screenshots}>
                {(shot) => {
                  const lbIdx = () => resolveLightboxIndex(shot.path, shot.caption);
                  const label = () => shot.caption || shotBasename(shot.path);
                  return (
                    <Show
                      when={lbIdx() >= 0}
                      fallback={
                        <span
                          data-board-screenshot-chip={shot.path}
                          data-rc-tip={shot.path}
                          class="inline-flex items-center gap-1.5 rounded-lg border border-border bg-surface-subtle px-2 py-1 text-2xs text-fg-secondary cursor-default max-w-full"
                        >
                          <Iconify icon="iconoven:images" size={12} class="text-accent shrink-0" />
                          <span class="truncate font-medium text-fg">{label()}</span>
                        </span>
                      }
                    >
                      <button
                        type="button"
                        ref={press}
                        data-board-screenshot-chip={shot.path}
                        data-rc-tip={`Open fullscreen: ${label()}`}
                        onClick={() => {
                          const idx = lbIdx();
                          if (idx >= 0) props.onOpenLightbox(idx);
                        }}
                        class="inline-flex items-center gap-1.5 rounded-lg border border-border bg-surface-subtle px-2 py-1 text-2xs text-fg-secondary hover:border-border-strong hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer max-w-full"
                      >
                        <Iconify icon="iconoven:images" size={12} class="text-accent shrink-0" />
                        <span class="truncate font-medium text-fg">{label()}</span>
                        <Iconify icon="iconoven:maximize" size={11} class="text-fg-muted shrink-0" />
                      </button>
                    </Show>
                  );
                }}
              </For>
            </div>
          </Show>
        </article>
      </Show>
    </>
  );
}

export function SwarmBoardTab() {
  const swarm = useContext(SwarmCtx);
  if (!swarm) return null;

  const [search, setSearch] = createSignal("");
  const [kindFilter, setKindFilter] = createSignal<BoardKindFilter>("all");
  const [channelFilter, setChannelFilter] = createSignal<string>("all");
  const [authorFilter, setAuthorFilter] = createSignal<string>("all");
  const [authorMenuOpen, setAuthorMenuOpen] = createSignal(false);
  const [jumpMenuOpen, setJumpMenuOpen] = createSignal(false);
  const [jumpInput, setJumpInput] = createSignal("");
  const [atBottom, setAtBottom] = createSignal(true);

  let authorBtnRef: HTMLButtonElement | undefined;
  let jumpBtnRef: HTMLButtonElement | undefined;
  let feedEl: HTMLDivElement | undefined;

  const snap = () => swarm.activeSwarm();
  const headSeq = () => snap()?.headSeq ?? 0;
  const mentionUniverse = createMemo(
    () => buildSwarmMentionUniverse(snap()),
    undefined,
    { equals: swarmMentionUniverseEqual },
  );
  const memberAntStateByLower = createMemo(() => {
    const map = new Map<string, SwarmAntState>();
    for (const m of snap()?.members ?? []) {
      const st: SwarmAntState = m.killed
        ? "killed"
        : m.lastError
          ? "error"
          : swarmMemberStatusMeta(m).effectiveState;
      map.set(m.name.toLowerCase(), st);
    }
    return map;
  });
  const antStateFor = (agent: string): SwarmAntState =>
    memberAntStateByLower().get(agent.trim().toLowerCase()) ?? "idle";
  const channels = createMemo(() => snap()?.channels ?? []);
  const extraChannels = createMemo(() =>
    channels().filter((ch) => ch.name.toLowerCase() !== "main"),
  );
  const authors = createMemo(
    () => {
      const sw = snap();
      if (!sw) return [];
      const set = new Set<string>();
      for (const m of sw.members) set.add(m.name);
      for (const msg of sw.messages) set.add(msg.agent);
      return Array.from(set).sort((a, b) => {
        if (a === "coordinator") return -1;
        if (b === "coordinator") return 1;
        return a.localeCompare(b);
      });
    },
    undefined,
    { equals: arrayShallowEqual },
  );

  const filteredMessages = createMemo(() => {
    const sw = snap();
    if (!sw) return [];
    const q = search().trim().toLowerCase();
    const kf = kindFilter();
    const cf = channelFilter();
    const af = authorFilter();

    return sw.messages.filter((msg) => {
      const kind: ClassifiedBoardKind = classifyBoardMessage(msg);
      if (kf !== "all" && kind !== kf) return false;
      if (cf !== "all") {
        const msgCh = (msg.channel || "main").toLowerCase();
        if (msgCh !== cf.toLowerCase()) return false;
      }
      if (af !== "all" && msg.agent.toLowerCase() !== af.toLowerCase()) return false;
      if (q) {
        const hay = `${msg.agent} #${msg.seq} ${msg.channel ?? ""} ${msg.text}`.toLowerCase();
        if (!hay.includes(q)) return false;
      }
      return true;
    });
  });

  const filteredSeqs = createMemo(
    () => filteredMessages().map((m) => m.seq),
    undefined,
    { equals: arrayShallowEqual },
  );
  const msgBySeq = createMemo(() => {
    const map = new Map<number, SwarmBoardMessage>();
    for (const m of filteredMessages()) map.set(m.seq, m);
    return map;
  });

  const hasFilters = () =>
    Boolean(search().trim() || kindFilter() !== "all" || channelFilter() !== "all" || authorFilter() !== "all");

  const clearAllFilters = () => {
    setSearch("");
    setKindFilter("all");
    setChannelFilter("all");
    setAuthorFilter("all");
  };

  let prevSwarmId: string | undefined;
  let prevTailSeq = 0;
  createEffect(() => {
    const nextId = snap()?.swarmId;
    if (nextId !== prevSwarmId) {
      prevSwarmId = nextId;
      clearAllFilters();
      setAuthorMenuOpen(false);
      setJumpMenuOpen(false);
      setJumpInput("");
      setAtBottom(true);
      prevTailSeq = 0;
    }
  });

  const unreadDividerSeq = () => swarm.unreadDividerSeq();
  const firstUnreadSeq = createMemo(() => {
    const base = unreadDividerSeq();
    if (!base) return null;
    const hit = filteredMessages().find((m) => m.seq > base && m.kind !== "control");
    return hit?.seq ?? null;
  });

  const scrollToBottom = (smooth = true) => {
    if (!feedEl) return;
    feedEl.scrollTo({
      top: feedEl.scrollHeight,
      behavior: smooth ? "smooth" : "auto",
    });
    const sw = snap();
    if (sw) swarm.markBoardSeen(sw.headSeq, sw.coordinatorSessionId);
  };

  // Auto-follow bottom ONLY when a newer tail seq arrives while pinned at bottom
  // (prepending older history via "Show earlier posts" keeps tail seq unchanged).
  createEffect(() => {
    const msgs = filteredMessages();
    const lastSeq = msgs.length > 0 ? msgs[msgs.length - 1]!.seq : 0;
    if (lastSeq > prevTailSeq && atBottom() && !swarm.highlightedSeq()) {
      queueMicrotask(() => {
        if (feedEl) feedEl.scrollTop = feedEl.scrollHeight;
      });
    }
    prevTailSeq = lastSeq;
  });

  // Scroll highlighted #seq into view whenever highlightedSeq changes or target message loads.
  // Clear active filters once when a NEW jump target is hidden by filters (never wipe user's
  // subsequent manual filtering while an earlier highlight is still fading).
  let prevHandledHighlightSeq: number | null = null;
  createEffect(() => {
    const targetSeq = swarm.highlightedSeq();
    if (!targetSeq) {
      prevHandledHighlightSeq = null;
      return;
    }
    const isNewJump = targetSeq !== prevHandledHighlightSeq;
    if (isNewJump) {
      prevHandledHighlightSeq = targetSeq;
      const visibleNow = untrack(filteredMessages).some((m) => m.seq === targetSeq);
      if (!visibleNow && untrack(hasFilters)) {
        clearAllFilters();
        return;
      }
    }
    void filteredMessages();
    if (!feedEl) return;
    queueMicrotask(() => {
      const row = feedEl?.querySelector<HTMLElement>(`[data-board-seq="${targetSeq}"]`);
      if (row) {
        row.scrollIntoView({ behavior: "smooth", block: "center" });
      }
    });
  });

  // Mark board seen on unmount/mount
  createEffect(() => {
    const sw = snap();
    if (sw && atBottom()) {
      swarm.markBoardSeen(sw.headSeq, sw.coordinatorSessionId);
    }
  });
  onCleanup(() => {
    const sw = snap();
    if (sw) swarm.markBoardSeen(sw.headSeq, sw.coordinatorSessionId);
  });

  const handleMentionClick = (token: string) => {
    if (token.startsWith("@#")) {
      const ch = token.slice(2);
      const matchedCh = channels().find((c) => c.name.toLowerCase() === ch.toLowerCase());
      if (matchedCh) {
        setChannelFilter(matchedCh.name);
      }
      return;
    }
    const name = token.slice(1);
    if (name.toLowerCase() === "all") {
      setAuthorFilter("all");
      return;
    }
    const matched = authors().find((a) => a.toLowerCase() === name.toLowerCase());
    if (matched) {
      setAuthorFilter((cur) => (cur === matched ? "all" : matched));
    } else {
      setSearch(token);
    }
  };

  const handleJumpSubmit = (e: Event) => {
    e.preventDefault();
    const cleaned = jumpInput().replace(/^#/, "").trim();
    const seq = Number(cleaned);
    if (!Number.isSafeInteger(seq) || seq <= 0) return;
    setJumpMenuOpen(false);
    setJumpInput("");
    clearAllFilters();
    void swarm.jumpToSeq(seq);
  };

  const handleJumpInline = (seq: number) => {
    clearAllFilters();
    void swarm.jumpToSeq(seq);
  };

  return (
    <Show when={snap()}>
      {(sw) => (
        <div data-swarm-tab-panel="board" class="flex flex-col flex-1 min-h-0 relative">
          {/* Sticky compact filter toolbar */}
          <div class="shrink-0 border-b border-border-subtle bg-surface px-3.5 py-2 space-y-2">
            <div class="flex items-center gap-1.5 min-w-0">
              <div class="relative flex-1 min-w-0">
                <Iconify
                  icon="iconoven:search"
                  size={12}
                  class="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2 text-fg-muted"
                />
                <input
                  type="search"
                  data-swarm-board-search
                  aria-label="Search board messages"
                  placeholder="Search board…"
                  value={search()}
                  onInput={(e) => setSearch(e.currentTarget.value)}
                  class="w-full h-7 rounded-lg border border-border bg-surface-subtle pl-7 pr-2 text-xs text-fg placeholder:text-fg-muted focus:outline-none focus:border-accent"
                />
              </div>

              {/* Author filter FloatMenu */}
              <button
                ref={authorBtnRef}
                type="button"
                data-swarm-author-filter
                aria-expanded={authorMenuOpen()}
                data-rc-tip="Filter by author"
                onClick={() => setAuthorMenuOpen((v) => !v)}
                class={`inline-flex h-7 items-center gap-1 rounded-lg border px-2 text-2xs font-medium shrink-0 transition-colors cursor-pointer ${
                  authorFilter() !== "all"
                    ? "border-accent bg-accent-subtle text-fg"
                    : "border-border bg-surface-subtle text-fg-secondary hover:bg-surface-muted hover:text-fg"
                }`}
              >
                <Show
                  when={authorFilter() !== "all"}
                  fallback={<Iconify icon="iconoven:user" size={11} class="shrink-0 text-fg-muted" />}
                >
                  <SwarmAntAvatar
                    name={authorFilter()}
                    state={antStateFor(authorFilter())}
                    variant="inline"
                    size="xs"
                  />
                </Show>
                <span class="truncate max-w-20">
                  {authorFilter() === "all" ? "Author" : authorFilter()}
                </span>
                <Iconify icon="iconoven:chevron-down" size={11} class="shrink-0 text-fg-muted" />
              </button>
              <FloatMenu
                anchor={() => authorBtnRef}
                open={authorMenuOpen()}
                onClose={() => setAuthorMenuOpen(false)}
                placement="bottom-end"
                width="13rem"
                aria-label="Filter by author"
              >
                <button
                  type="button"
                  role="menuitemradio"
                  aria-checked={authorFilter() === "all"}
                  onClick={() => {
                    setAuthorFilter("all");
                    setAuthorMenuOpen(false);
                  }}
                  class="w-full flex items-center justify-between gap-2 rounded-lg px-2.5 py-1.5 text-left text-xs hover:bg-surface-muted cursor-pointer"
                >
                  <span class={authorFilter() === "all" ? "font-medium text-fg" : "text-fg-secondary"}>
                    All authors
                  </span>
                  <Show when={authorFilter() === "all"}>
                    <Iconify icon="iconoven:check" size={12} class="text-accent shrink-0" />
                  </Show>
                </button>
                <div class="my-1 border-t border-border-subtle" />
                <div class="max-h-56 overflow-y-auto">
                  <For each={authors()}>
                    {(author) => (
                      <button
                        type="button"
                        role="menuitemradio"
                        aria-checked={authorFilter() === author}
                        onClick={() => {
                          setAuthorFilter(author);
                          setAuthorMenuOpen(false);
                        }}
                        class="w-full flex items-center gap-2 rounded-lg px-2.5 py-1.5 text-left text-xs hover:bg-surface-muted cursor-pointer"
                      >
                        <SwarmAntAvatar
                          name={author}
                          state={antStateFor(author)}
                          variant="inline"
                          size="xs"
                        />
                        <span class={`truncate flex-1 ${authorFilter() === author ? "font-medium text-fg" : "text-fg-secondary"}`}>
                          {author}
                        </span>
                        <Show when={authorFilter() === author}>
                          <Iconify icon="iconoven:check" size={12} class="text-accent shrink-0" />
                        </Show>
                      </button>
                    )}
                  </For>
                </div>
              </FloatMenu>

              {/* Jump to #seq trigger */}
              <button
                ref={jumpBtnRef}
                type="button"
                data-swarm-jump-trigger
                aria-expanded={jumpMenuOpen()}
                data-rc-tip="Jump to message sequence"
                onClick={() => setJumpMenuOpen((v) => !v)}
                class="inline-flex h-7 items-center gap-1 rounded-lg border border-border bg-surface-subtle px-2 font-mono text-2xs text-fg-secondary hover:bg-surface-muted hover:text-fg shrink-0 transition-colors cursor-pointer"
              >
                <Iconify icon="iconoven:hashtag" size={11} class="shrink-0 text-fg-muted" />
                <span>Jump</span>
              </button>
              <FloatMenu
                anchor={() => jumpBtnRef}
                open={jumpMenuOpen()}
                onClose={() => setJumpMenuOpen(false)}
                placement="bottom-end"
                width="13rem"
                role="dialog"
                aria-label="Jump to sequence number"
              >
                <form onSubmit={handleJumpSubmit} class="p-1.5 space-y-2">
                  <label class="block text-2xs font-medium text-fg-secondary">
                    Jump to sequence (1–{sw().headSeq || 1})
                  </label>
                  <div class="flex items-center gap-1.5">
                    <input
                      type="number"
                      min={1}
                      max={Math.max(1, sw().headSeq)}
                      data-swarm-jump-input
                      placeholder="seq"
                      value={jumpInput()}
                      onInput={(e) => setJumpInput(e.currentTarget.value)}
                      class="w-full h-7 rounded-lg border border-border bg-surface-subtle px-2 font-mono text-xs text-fg focus:outline-none focus:border-accent"
                    />
                    <button
                      type="submit"
                      ref={press}
                      data-swarm-jump-submit
                      class="ui-button ui-button-primary ui-button-xs h-7 shrink-0"
                    >
                      <span class="ui-button-label">Go</span>
                    </button>
                  </div>
                </form>
              </FloatMenu>
            </div>

            {/* Kind pills + optional Channel selector */}
            <div class="flex items-center justify-between gap-2 flex-wrap">
              <div class="flex items-center gap-1 flex-wrap">
                <For each={KIND_FILTERS}>
                  {(f) => {
                    const active = () => kindFilter() === f.id;
                    return (
                      <button
                        type="button"
                        ref={press}
                        data-swarm-filter-chip={f.id}
                        aria-pressed={active()}
                        onClick={() => setKindFilter(f.id)}
                        class={`rounded-pill border px-2 py-0.5 text-2xs font-medium transition-colors cursor-pointer ${
                          active()
                            ? "border-border-strong bg-surface-muted text-fg"
                            : "border-transparent bg-transparent text-fg-muted hover:bg-surface-subtle hover:text-fg-secondary"
                        }`}
                      >
                        {f.label}
                      </button>
                    );
                  }}
                </For>
                <Show when={hasFilters()}>
                  <button
                    type="button"
                    onClick={clearAllFilters}
                    class="text-2xs text-accent hover:underline px-1 cursor-pointer"
                  >
                    Reset
                  </button>
                </Show>
              </div>

              {/* Channel selector — shown ONLY when channels exist */}
              <Show when={channels().length > 0}>
                <div class="flex items-center gap-1 overflow-x-auto" data-swarm-channel-bar>
                  <span class="hidden sm:inline-block h-3.5 w-px bg-border-subtle shrink-0 mr-0.5" aria-hidden="true" />
                  <button
                    type="button"
                    data-swarm-channel-all
                    onClick={() => setChannelFilter("all")}
                    class={`rounded-inner border px-1.5 py-0.5 text-2xs cursor-pointer transition-colors shrink-0 ${
                      channelFilter() === "all"
                        ? "border-border-strong bg-surface-muted text-fg font-medium"
                        : "border-transparent text-fg-muted hover:text-fg"
                    }`}
                  >
                    All channels
                  </button>
                  <button
                    type="button"
                    onClick={() => setChannelFilter("main")}
                    class={`rounded-inner border px-1.5 py-0.5 font-mono text-2xs cursor-pointer transition-colors shrink-0 ${
                      channelFilter() === "main"
                        ? "border-border-strong bg-surface-muted text-fg font-medium"
                        : "border-transparent text-fg-muted hover:text-fg"
                    }`}
                  >
                    #main
                  </button>
                  <For each={extraChannels()}>
                    {(ch) => (
                      <button
                        type="button"
                        data-swarm-channel-pill={ch.name}
                        data-rc-tip={ch.topic || `#${ch.name} (${ch.members.length} members)`}
                        onClick={() => setChannelFilter(ch.name)}
                        class={`rounded-inner border px-1.5 py-0.5 font-mono text-2xs cursor-pointer transition-colors shrink-0 ${
                          channelFilter() === ch.name
                            ? "border-border-strong bg-surface-muted text-fg font-medium"
                            : "border-transparent text-fg-muted hover:text-fg"
                        }`}
                      >
                        #{ch.name}
                      </button>
                    )}
                  </For>
                </div>
              </Show>
            </div>
          </div>

          {/* Windowed incremental board feed */}
          <div
            ref={feedEl}
            data-swarm-board-feed
            onScroll={(e) => {
              const el = e.currentTarget;
              const dist = el.scrollHeight - el.scrollTop - el.clientHeight;
              const pinned = dist <= 32;
              setAtBottom(pinned);
              if (pinned) {
                swarm.markBoardSeen(sw().headSeq, sw().coordinatorSessionId);
              }
            }}
            class="rc-swarm-tab-body flex-1 min-h-0 overflow-y-auto overscroll-contain px-3.5 py-3 space-y-2.5 select-text"
          >
            {/* Show earlier posts banner when tailFromSeq > 1 */}
            <Show when={sw().tailFromSeq > 1}>
              <div class="flex justify-center pb-1">
                <button
                  type="button"
                  ref={press}
                  data-swarm-load-earlier
                  disabled={swarm.loadingPage()}
                  onClick={() => void swarm.loadEarlierMessages(200)}
                  class="inline-flex items-center gap-1.5 rounded-pill border border-border bg-surface px-3 py-1 text-2xs font-medium text-fg-secondary hover:border-border-strong hover:text-fg transition-colors cursor-pointer disabled:opacity-60"
                >
                  <Show
                    when={!swarm.loadingPage()}
                    fallback={<NeuralMatrixLoader size={10} class="text-accent" />}
                  >
                    <Iconify icon="iconoven:arrow-up-right" size={11} class="text-fg-muted -rotate-45" />
                  </Show>
                  <span class="tabular-nums">
                    {swarm.loadingPage()
                      ? "Loading earlier posts…"
                      : `Show earlier posts (#1–#${sw().tailFromSeq - 1})`}
                  </span>
                </button>
              </div>
            </Show>

            <Show
              when={filteredMessages().length > 0}
              fallback={
                <div class="rc-swarm-card px-3.5 py-6 text-center text-xs text-fg-muted">
                  {hasFilters()
                    ? "No board messages match the current filters."
                    : "No board messages posted yet."}
                </div>
              }
            >
              <For each={filteredSeqs()}>
                {(seq) => {
                  const msg = () => msgBySeq().get(seq);
                  return (
                    <Show when={msg()}>
                      {(resolved) => (
                        <BoardMessageCard
                          msg={resolved()}
                          antState={antStateFor(resolved().agent)}
                          isHighlighted={swarm.highlightedSeq() === seq}
                          showUnreadDivider={firstUnreadSeq() === seq}
                          unreadDividerSeq={unreadDividerSeq()}
                          mentionUniverse={mentionUniverse()}
                          headSeq={headSeq}
                          screenshots={sw().screenshots ?? []}
                          onToggleAuthor={(agent) => setAuthorFilter((cur) => (cur === agent ? "all" : agent))}
                          onClickMention={handleMentionClick}
                          onClickSeq={handleJumpInline}
                          onOpenLightbox={(idx) => swarm.openLightbox(idx)}
                        />
                      )}
                    </Show>
                  );
                }}
              </For>
            </Show>
          </div>

          {/* Floating Jump to latest button when scrolled up */}
          <Show when={!atBottom()}>
            <div class="pointer-events-none absolute inset-x-0 bottom-3 flex justify-center">
              <button
                type="button"
                ref={press}
                data-swarm-jump-latest
                onClick={() => scrollToBottom(true)}
                class="pointer-events-auto inline-flex items-center gap-1.5 rounded-pill border border-border-strong bg-surface-raised px-3 py-1 text-2xs font-medium text-fg shadow-raised hover:bg-surface-muted transition-colors cursor-pointer"
              >
                <Iconify icon="iconoven:arrow-down" size={11} class="text-accent shrink-0" />
                <span>Jump to latest</span>
              </button>
            </div>
          </Show>
        </div>
      )}
    </Show>
  );
}
