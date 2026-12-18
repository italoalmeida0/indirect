import { Show } from "solid-js";
import { Icon as Iconify } from "../../components/icon";
import { press } from "../../ds/motion/press";
import { formatExactTimestamp, relativeTimeAgo } from "../utils/format";

/** Shared transcript action button with mouse, keyboard and touch targets. */
export function MsgIconBtn(props: {
  tip: string;
  icon: string;
  size?: number;
  compact?: boolean;
  danger?: boolean;
  disabled?: boolean;
  copied?: boolean;
  onClick: () => void;
}) {
  return (
    <button
      type="button"
      ref={press}
      onClick={props.onClick}
      disabled={props.disabled}
      class={
        props.compact
          ? `rc-msg-action relative inline-flex items-center justify-center p-1 rounded-inner text-fg-muted hover:text-fg hover:bg-surface-muted transition-colors cursor-pointer disabled:opacity-40 ${props.danger ? "hover:text-danger hover:bg-danger-subtle" : ""}`
          : `rc-msg-action relative inline-flex items-center justify-center p-1.5 rounded-inner text-fg-muted hover:text-fg ${props.danger ? "hover:text-danger hover:bg-danger-subtle" : "hover:bg-surface-muted"} transition-colors cursor-pointer disabled:opacity-40`
      }
      data-rc-tip={props.copied ? "Copied" : props.tip}
      aria-label={props.tip}
    >
      <Iconify icon={props.copied ? "lucide:check" : props.icon} size={props.size ?? (props.compact ? 13 : 14)} class={props.copied ? "text-success" : ""} />
    </button>
  );
}

export interface MsgActionState {
  forking: boolean;
  canFork: boolean;
  showFork?: boolean;
  showCopy: boolean;
  copied: boolean;
  timestamp?: number;
  now?: () => number;
  onFork: () => void;
  onCopy: () => void;
}

/** Hover actions + subtle timestamp for user bubbles (timestamp + fork/copy/edit). */
export function UserMsgActions(props: MsgActionState & { showEdit?: boolean; onEdit: () => void }) {
  const showFork = () => props.showFork !== false;
  const showEdit = () => props.showEdit !== false;
  const hasButtons = () => showFork() || props.showCopy || showEdit();
  const relTime = () => {
    const ts = props.timestamp;
    if (!ts || !Number.isFinite(ts) || ts <= 0) return "";
    return relativeTimeAgo(ts, props.now ? props.now() : Date.now());
  };
  const exactTime = () => {
    const ts = props.timestamp;
    return ts && Number.isFinite(ts) && ts > 0 ? formatExactTimestamp(ts) : "";
  };
  return (
    <Show when={hasButtons() || Boolean(relTime())}>
      <div class="flex items-center justify-end gap-1.5 mt-1">
        <Show when={relTime()}>
          {(label) => (
            <span
              data-msg-timestamp
              data-rc-tip={exactTime() || undefined}
              aria-label={exactTime() ? `Sent ${exactTime()}` : undefined}
              class="text-2xs text-fg-muted tabular-nums select-none"
            >
              {label()}
            </span>
          )}
        </Show>
        <Show when={hasButtons()}>
          <div class="rc-message-actions flex items-center gap-0.5 -mr-1.5 transition-opacity">
            <Show when={showFork()}>
              <MsgIconBtn tip="Fork conversation from here" icon="lucide:git-branch" compact disabled={props.forking || !props.canFork} onClick={props.onFork} />
            </Show>
            <Show when={props.showCopy}>
              <MsgIconBtn tip="Copy" icon="lucide:copy" compact copied={props.copied} onClick={props.onCopy} />
            </Show>
            <Show when={showEdit()}>
              <MsgIconBtn tip="Edit and resend" icon="lucide:pencil" compact onClick={props.onEdit} />
            </Show>
          </div>
        </Show>
      </div>
    </Show>
  );
}

/** Hover actions + subtle metadata for assistant bubbles (fork/copy/regenerate + duration · relative time). */
export function AssistantMsgActions(props: MsgActionState & { showRegenerate?: boolean; onRegenerate: () => void; duration?: string }) {
  const showFork = () => props.showFork !== false;
  const showRegenerate = () => props.showRegenerate !== false;
  const hasButtons = () => showFork() || props.showCopy || showRegenerate();
  const relTime = () => {
    const ts = props.timestamp;
    if (!ts || !Number.isFinite(ts) || ts <= 0) return "";
    return relativeTimeAgo(ts, props.now ? props.now() : Date.now());
  };
  const exactTime = () => {
    const ts = props.timestamp;
    return ts && Number.isFinite(ts) && ts > 0 ? formatExactTimestamp(ts) : "";
  };
  return (
    <Show when={hasButtons() || Boolean(props.duration) || Boolean(relTime())}>
      <div class="flex items-center gap-1.5 mt-1">
        <Show when={hasButtons()}>
          <div class="rc-message-actions flex items-center gap-0.5 -ml-1.5 transition-opacity">
            <Show when={showFork()}>
              <MsgIconBtn tip="Fork conversation from here" icon="lucide:git-branch" disabled={props.forking || !props.canFork} onClick={props.onFork} />
            </Show>
            <Show when={props.showCopy}>
              <MsgIconBtn tip="Copy" icon="lucide:copy" copied={props.copied} onClick={props.onCopy} />
            </Show>
            <Show when={showRegenerate()}>
              <MsgIconBtn tip="Regenerate response" icon="lucide:rotate-cw" onClick={props.onRegenerate} />
            </Show>
          </div>
        </Show>
        <Show when={props.duration || relTime()}>
          <div class="flex items-center gap-1.5 text-2xs text-fg-muted tabular-nums select-none">
            <Show when={props.duration}>
              <span
                data-turn-duration
                data-rc-tip={`Turn duration: ${props.duration}`}
                class="text-2xs text-fg-muted tabular-nums select-none"
                aria-label={`Turn duration: ${props.duration}`}
              >
                {props.duration}
              </span>
            </Show>
            <Show when={props.duration && relTime()}>
              <span aria-hidden="true" class="text-fg-muted/60">·</span>
            </Show>
            <Show when={relTime()}>
              {(label) => (
                <span
                  data-msg-timestamp
                  data-rc-tip={exactTime() || undefined}
                  aria-label={exactTime() ? `Sent ${exactTime()}` : undefined}
                  class="text-2xs text-fg-muted tabular-nums select-none"
                >
                  {label()}
                </span>
              )}
            </Show>
          </div>
        </Show>
      </div>
    </Show>
  );
}
