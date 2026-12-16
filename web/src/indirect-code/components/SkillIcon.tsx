import { Icon as Iconify } from "../../components/icon";
import { resolveSkillIcon } from "../utils/skillIcons";

export interface SkillIconProps {
  icon?: string;
  isBase?: boolean;
  fallback?: string;
  size?: number;
  strokeWidth?: number;
  class?: string;
}

/**
 * Offline, CSP-safe renderer for skill icons. Always resolves through the
 * build-time `virtual:icons` registry with a guaranteed fallback glyph so an
 * unrecognized or omitted icon never renders an empty SVG box.
 */
export function SkillIcon(props: SkillIconProps) {
  const resolved = () => resolveSkillIcon(props.icon, Boolean(props.isBase), props.fallback);
  return (
    <Iconify
      icon={resolved()}
      size={props.size ?? 14}
      strokeWidth={props.strokeWidth}
      class={props.class}
    />
  );
}
