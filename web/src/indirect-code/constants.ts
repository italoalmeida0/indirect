/**
 * Canonical reasoning effort levels offered by the UI. The daemon accepts
 * these (and more aliases); providers clamp them internally (see
 * indirect-code-daemon/packages/provider/reasoning.go). "none" is an explicit
 * off — NormalizeReasoning maps it to the disabled state.
 */
export const REASONING_LEVELS = ["none", "minimum", "low", "medium", "high", "xhigh", "max"] as const;

export const REASONING_LABELS: Record<string, string> = {
  none: "OFF",
  off: "OFF",
  minimum: "MIN",
  min: "MIN",
  low: "LOW",
  medium: "MED",
  med: "MED",
  medi: "MED",
  high: "HIGH",
  xhigh: "XHIGH",
  max: "MAX",
};

/**
 * Slash command definitions for autocomplete palette.
 * Only commands NOT already configurable somewhere in the UI are listed:
 * model + reasoning effort live in the composer picker,
 * and help live in the surrounding UI.
 */
export const SLASH_COMMANDS = [
  {
    cmd: "/goal",
    icon: "iconoven:target",
    desc: "Run until the specified goal is completely finished.",
    args: "[duration] <prompt> | pause | resume | clear | status",
  },
  {
    cmd: "/auto",
    icon: "iconoven:shield-check",
    desc: "Allow safe workspace actions, ask on risky or outside operations.",
    args: "",
  },
  {
    cmd: "/ask",
    icon: "iconoven:hand-stop",
    desc: "Sandbox workspace and ask before edits or commands.",
    args: "",
  },
  {
    cmd: "/full",
    icon: "iconoven:shield-x",
    desc: "Skip workspace sandbox prompts (safety guards and rules still apply).",
    args: "",
  },
  {
    cmd: "/compact",
    icon: "iconoven:shrink",
    desc: "Compact the conversation now to free up the context window.",
    args: "",
  },
  {
    cmd: "/plugins",
    icon: "iconoven:puzzle",
    desc: "Open the Addons and MCP servers manager.",
    args: "",
  },
  {
    cmd: "/mcp",
    icon: "iconoven:plug",
    desc: "Open MCP servers status, tools, and authentication.",
    args: "",
  },
  {
    cmd: "/clear",
    icon: "iconoven:eraser",
    desc: "Start a fresh blank session (history is kept).",
    args: "",
  },
];

