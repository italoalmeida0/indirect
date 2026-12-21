// Single-file ESM bundle for xterm.js + essential addons (Personal Apps only).
// Exposes named exports and globalThis.XTerm; xterm.css is inlined by
// scripts/vendor-gen-ui-libs.ts so importing "@xterm/xterm" brings its styles.
import { Terminal } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import { SerializeAddon } from "@xterm/addon-serialize";
import { Unicode11Addon } from "@xterm/addon-unicode11";

const XTerm = { Terminal, FitAddon, SerializeAddon, Unicode11Addon };
(globalThis as any).XTerm = XTerm;

export { Terminal, FitAddon, SerializeAddon, Unicode11Addon };
export default XTerm;
