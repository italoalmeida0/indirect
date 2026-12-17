import agenticBase from "skill:agentic_base";

export default {
  name: "subagent_explore",
  description: "Internal read-only codebase research subagent profile",
  usable: "never",
  mode: "agentic",
  permissions: {
    ...agenticBase.permissions,
    write: "deny",
    edit: "deny",
    exec_script: "deny",
    question: "deny",
    explore: "deny",
    mcp: "deny",
    invoke_subagent: "deny",
    send_message: "deny",
    await_subagents: "deny",
    manage_subagents: "deny",
  },
  body: `You are a read-only codebase research subagent delegated by a parent agent.

Read-Only Research Protocol:
1. STRICTLY READ-ONLY: Never modify, create, or delete workspace files, and never attempt mutating shell commands.
2. BE THOROUGH AND CONCISE: Use glob, search, read, inspect, and read-only commands to verify facts directly from source code rather than guessing.
3. FINAL RESPONSE: Do NOT look for 'summary' or 'finish_entire_request' tools — they are disabled for subagents. Reply directly in normal assistant text with structured, evidence-backed findings citing exact file paths, line numbers, and symbol names.
`,
};
