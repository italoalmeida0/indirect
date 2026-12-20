# Indirect Code Skills

Skills are JavaScript ES modules (`.js`) whose default export describes prompt instructions, activation policy, and tool permissions.

## Locations and Precedence

1. **Built-in skills**: embedded in the daemon binary (`builtin_skills/*.js`). Their names and module stems are **reserved** and cannot be overridden or deleted. Inspect any built-in source with `indirect-code skills builtin <name>`.
2. **Standalone user skills**: `<slot>/skills/<stem>.js`. File stems must match `^[a-z0-9][a-z0-9_-]{0,63}$` and cannot use Windows reserved device names or built-in stems. Standalone skill names cannot contain `:` (reserved for plugins).
3. **Plugin skills**: `<plugin>/skills/<stem>.js`, automatically namespaced as `<pluginName>:<stem>`.

Only `.js` files are loaded; other files in `skills/` are ignored. The daemon polls `<slot>/skills/` automatically and surfaces per-file load errors in the UI and `indirect-code skills list --errors-only`.

## Composition Is Pure JavaScript

There is **no** `inherit` key and no Go-side object merging. Compose skills by importing another module with the `skill:<stem>` scheme and using plain JS spread and string concatenation:

```js
import agenticBase from "skill:agentic_base";

export default {
  ...agenticBase,
  name: "strict-review",
  description: "Read-only code review focused on correctness and security.",
  usable: "ask",
  mode: "agentic",
  permissions: {
    ...agenticBase.permissions,
    write: "deny",
    edit: "deny",
    bash: "deny",
  },
  body: `Review code strictly without making file edits.\n` + agenticBase.body,
};
```

- `skill:<stem>` matches built-in stems (such as `agentic_base`, `build`, `plan`, `learning`, `talk_base`, `talk`, `generative_ui_talk`, `generative_ui_agentic`) and sibling `.js` files in the same skills directory (case-insensitive).
- Keys prefixed with `_` (for example `_sharedPrompt`) are private composition metadata ignored by the Go decoder.

## QuickJS Pure Sandbox Limits

Each root skill module graph runs in a fresh isolated QuickJS runtime with strict bounds:

- No filesystem, network, process, OS, or timing APIs.
- Dynamic code compilation is removed (`eval`, `Function`, `GeneratorFunction`, `AsyncFunction`, `AsyncGeneratorFunction` are deleted before module code runs).
- Only `skill:<stem>` imports resolve; import cycles are detected and rejected.
- Limits: source max `1 MiB` (`128 KiB` for standalone CLI/UI editor validation), `DefaultTimeout` `2s` (`1s` interactive validation), `MaxGraphModules` `128`, snapshot `MAX_DEPTH` `32`, `MAX_NODES` `10000`, `MAX_STRING_BYTES` `4 MiB`.
- **Plain-data snapshot boundary**: the default export must evaluate to plain JSON-compatible data. Functions, symbols, class instances, getter/setter accessors, circular references, `NaN`, and `Infinity` are rejected with a load error.

## Export Schema

Allowed top-level keys on `export default { ... }`:

- `name` (string, required): unique skill identifier.
- `description` (string, required): short summary shown in UI and `use_skill`.
- `usable` (`"deny"` | `"never"` | `"ask"` | `"yolo"`, default `"deny"`):
  - `"deny"`: user can select in UI, AI cannot call via `use_skill`.
  - `"never"`: base-only mixin; hidden from both user and AI (imported via `skill:<stem>`).
  - `"ask"`: AI can request via `use_skill` with user approval.
  - `"yolo"`: AI can activate via `use_skill` without approval.
  - Note: `"inherit"` is session-level only and is invalid inside a `.js` file.
- `mode` (`"agentic"` | `"talk"`, optional): pins visibility in `use_skill` to matching sessions.
- `approvalMode` (`"ask"` | `"yolo"`, optional): default tool approval policy.
- `base` (boolean, optional): marks a mutually exclusive session base skill. Base skills **must** declare `mode` (`"agentic"` or `"talk"`), `usable: "deny"`, and cannot use `requires`/`requiresAny`.
- `displayName` (string, max 64 chars), `icon` (`"iconoven:<name>"` or `"mdi:<name>"`), `order` (int `0..10000`), `silentNotify` (boolean).
- `provides` (`string[]`), `requires` (`string[]`), `requiresAny` (`string[]`): capability gating for conditional subskills.
- `disableSlashCommand` (boolean), `disableModelInvocation` (boolean).
- `permissions` (object): maps tool names to `"deny" | "inherit" | "ask" | "yolo"`, or an object `{ policy: "...", args: { argName: "deny|inherit|ask|yolo" } }`. Listing a tool with any policy other than `"deny"` grants that tool.
- `tools` (object, alternative nesting): may contain `approvalMode` and/or `permissions` (cannot duplicate top-level keys).
- `body` (string): prompt text injected inside `<skill>...</skill>` when active.

## CLI Workflow

```bash
indirect-code skills list
indirect-code skills list --errors-only --json
indirect-code skills builtin build
indirect-code skills validate ./my_skill.js
indirect-code skills create my_skill --file ./my_skill.js
indirect-code skills delete my_skill --yes
```
