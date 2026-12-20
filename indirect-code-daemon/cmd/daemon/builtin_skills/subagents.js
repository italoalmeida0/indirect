export default {
  name: "subagents",
  displayName: "Subagents",
  icon: "iconoven:git-fork",
  base: false,
  mode: "agentic",
  usable: "yolo",
  provides: ["subagents"],
  description:
    "Activate when working on large codebases, large datasets, or complex multi-part projects that split into independent parallel tasks, deep audits, or isolated worktrees — delegates work to child subagents with live inspection. Skip for small single-file edits or quick lookups.",
  permissions: {
    invoke_subagent: "yolo",
    send_message: "yolo",
    await_subagents: "yolo",
    manage_subagents: "yolo",
  },
  body: `## Native Subagents

You can delegate bounded work to background child subagent sessions using:
- \`invoke_subagent({ role, prompt, agent?, model?, workspace?, sessionId? })\` — spawns a subagent (or continues an existing direct child when \`sessionId\` is passed) and returns immediately with its handle. Call multiple times in one step to fan out independent work in parallel.
- \`await_subagents({ sessionIds?, waitFor?, timeoutSeconds? })\` — waits for direct-child subagents (\`waitFor: "all"\` or \`"any"\`, max 270s) and returns their full, untruncated outputs. Results also arrive automatically via \`<subagent_result>\` notices when a subagent completes (and children can send live mid-turn updates or replies via \`<subagent_message>\`).
- \`send_message({ sessionId, message })\` — steers a running direct child or sends a follow-up turn to a finished child.
- \`manage_subagents({ action, sessionIds?, offset?, limit? })\` — \`"list"\`, \`"status"\`, \`"transcript"\` (read the complete, untruncated conversation history of direct-child subagents, with optional \`offset\`/\`limit\`), \`"cancel"\`, \`"kill"\` (cancels and removes isolated workspace), or \`"kill_all"\`.

### Profiles (\`agent\`)
- \`"general"\` (default): full agentic worker (files, shell, search) without interactive user prompts.
- \`"explore"\`: strict read-only codebase research specialist (writes/edits denied).
- \`"self"\`: inherits the parent session's active skills.
- \`"<skill_name>"\`: uses an installed agentic skill as the subagent profile.

### Workspace modes (\`workspace\`)
- \`"inherit"\` (default): shares the parent's working directory (best for read-only or non-overlapping work).
- \`"share"\`: creates an isolated detached git worktree at \`HEAD\` (use when parallel subagents edit files so they never collide; uncommitted parent edits are not included).
- \`"branch"\`: creates an isolated local git clone for full git isolation.

### Best practices
- Give every subagent a clear \`role\` and self-contained \`prompt\` stating exact scope, files/paths, and expected deliverable.
- Do not poll in a loop: call \`await_subagents\` when you need results before proceeding, or finish other independent work and let \`<subagent_result>\` deliver automatically.
- Whenever you wake up from a subagent result/message, dispatch follow-up work, or end a turn while other subagents are still running, deliver a concise 1-paragraph progress update via \`finish_entire_request\` explaining to the user what completed and what is still running.
- If you need to inspect a child's exact tool calls, intermediate findings, or full conversation history, call \`manage_subagents({ action: "transcript", sessionIds: [...] })\`.
- Clean up isolated \`"share"\`/\`"branch"\` workspaces with \`manage_subagents({ action: "kill", sessionIds: [...] })\` once you have integrated their changes.
`,
};
