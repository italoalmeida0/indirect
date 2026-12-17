import { Show } from "solid-js";
import { Icon as Iconify } from "../../components/icon";
import { press } from "../../ds/motion/press";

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
  onFork: () => void;
  onCopy: () => void;
}

/** Hover actions for user bubbles (fork/copy/edit). */
export function UserMsgActions(props: MsgActionState & { showEdit?: boolean; onEdit: () => void }) {
  const showFork = () => props.showFork !== false;
  const showEdit = () => props.showEdit !== false;
  return (
    <Show when={showFork() || props.showCopy || showEdit()}>
      <div class="rc-message-actions flex items-center gap-0.5 -mr-1.5 mt-1 transition-opacity">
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
  );
}

/** Hover actions for assistant bubbles (fork/copy/regenerate). */
export function AssistantMsgActions(props: MsgActionState & { showRegenerate?: boolean; onRegenerate: () => void; duration?: string }) {
  const showFork = () => props.showFork !== false;
  const showRegenerate = () => props.showRegenerate !== false;
  return (
    <Show when={showFork() || props.showCopy || showRegenerate() || Boolean(props.duration)}>
      <div class="rc-message-actions flex items-center gap-0.5 -ml-1.5 mt-1 transition-opacity">
        <Show when={showFork()}>
          <MsgIconBtn tip="Fork conversation from here" icon="lucide:git-branch" disabled={props.forking || !props.canFork} onClick={props.onFork} />
        </Show>
        <Show when={props.showCopy}>
          <MsgIconBtn tip="Copy" icon="lucide:copy" copied={props.copied} onClick={props.onCopy} />
        </Show>
        <Show when={showRegenerate()}>
          <MsgIconBtn tip="Regenerate response" icon="lucide:rotate-cw" onClick={props.onRegenerate} />
        </Show>
        <Show when={props.duration}>
          <span data-turn-duration data-rc-tip={`Turn duration: ${props.duration}`} class="ml-1.5 text-2xs text-fg-muted tabular-nums" aria-label={`Turn duration: ${props.duration}`}>{props.duration}</span>
        </Show>
      </div>
    </Show>
  );
}
