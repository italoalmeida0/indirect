import { readFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import path from "node:path";
import { beforeAll, describe, expect, mock, test } from "bun:test";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import type { DaemonCommand, DaemonMessage } from "../web/src/indirect-code/daemon-protocol";
import type { PendingApproval, SubagentInfo } from "../web/src/indirect-code/types";

mock.module("virtual:icons", () => ({ registry: {} }));

const { SKILL_ICON_CATALOG } = await import("../web/src/indirect-code/utils/skillIcons");
const { normalizeSession } = await import("../web/src/indirect-code/store/sessions");
const { areSessionsEqual } = await import("../web/src/indirect-code/hooks/useMirror");
const { normalizeSessionMessages } = await import("../web/src/indirect-code/transcript/updaters");
const { DAEMON_BUILTIN_TOOLS, isDaemonBuiltinTool, toolCatOf } = await import(
  "../web/src/indirect-code/utils/tools"
);
const {
  extractSubagentSessionId,
  formatModelDisplayName,
  isSubagentToolName,
  parseAwaitSubagentsView,
  parseInvokeSubagentView,
  parseManageSubagentsView,
  parseSendMessageView,
  workspaceBadgeMeta,
} = await import("../web/src/indirect-code/utils/subagentTools");
const { toolSummary } = await import("../web/src/indirect-code/transcript");
const { specialTitle } = await import("../web/src/indirect-code/utils/titles");
const { createTurnNotify } = await import("../web/src/indirect-code/hooks/useTurnNotify");
const { projectNavLayers } = await import("../web/src/indirect-code/hooks/useBackNavigation");

const ROOT = path.join(import.meta.dir, "..");
const readWeb = (rel: string) => readFileSync(path.join(ROOT, rel), "utf8");

let clientMod: {
  createRoot: typeof import("solid-js").createRoot;
  createSignal: typeof import("solid-js").createSignal;
  createSubagents: typeof import("../web/src/indirect-code/hooks/useSubagents").createSubagents;
  normalizeSubagentInfo: typeof import("../web/src/indirect-code/hooks/useSubagents").normalizeSubagentInfo;
  createChildInspector: typeof import("../web/src/indirect-code/hooks/useChildInspector").createChildInspector;
  createTranscript: typeof import("../web/src/indirect-code/hooks/useTranscript").createTranscript;
  normalizePendingApproval: typeof import("../web/src/indirect-code/hooks/useTranscript").normalizePendingApproval;
  createSessionOptions: typeof import("../web/src/indirect-code/hooks/useSessionOptions").createSessionOptions;
};

let renderApprovalSsr: (opts: {
  approval: PendingApproval | null;
  queueIndex?: number;
  queueTotal?: number;
  withInspect?: boolean;
}) => string;

beforeAll(async () => {
  // 1. Client-mode Solid bundle for reactive hooks (useSubagents, useChildInspector, useTranscript)
  const solidClientPath = path.join(ROOT, "node_modules", "solid-js", "dist", "solid.js");
  const solidStorePath = path.join(ROOT, "node_modules", "solid-js", "store", "dist", "store.js");
  const hookEntry = path.join(ROOT, "web", "src", "indirect-code", "__client_subagents_entry__.ts");
  const hookRes = await Bun.build({
    entrypoints: [hookEntry],
    target: "bun",
    format: "esm",
    plugins: [
      {
        name: "solid-client-subagents",
        setup(build) {
          build.onResolve({ filter: /__client_subagents_entry__\.ts$/ }, () => ({ path: hookEntry }));
          build.onLoad({ filter: /__client_subagents_entry__\.ts$/ }, () => ({
            contents: `
              export { createRoot, createSignal } from "solid-js";
              export { createSubagents, normalizeSubagentInfo } from "./hooks/useSubagents";
              export { createChildInspector } from "./hooks/useChildInspector";
              export { createTranscript, normalizePendingApproval } from "./hooks/useTranscript";
              export { createSessionOptions } from "./hooks/useSessionOptions";
            `,
            loader: "ts",
          }));
          build.onResolve({ filter: /^solid-js$/ }, () => ({ path: solidClientPath }));
          build.onResolve({ filter: /^solid-js\/store$/ }, () => ({ path: solidStorePath }));
        },
      },
    ],
  });
  if (!hookRes.success || hookRes.outputs.length === 0) {
    throw new Error(`Failed to bundle client Solid subagents hooks: ${JSON.stringify(hookRes.logs)}`);
  }
  const hookJs = await hookRes.outputs[0]!.text();
  clientMod = await import(
    `data:text/javascript;base64,${Buffer.from(hookJs, "utf8").toString("base64")}`
  );

  // 2. SSR bundle for ApprovalCard child provenance rendering
  const ssrEntry = path.join(ROOT, "web", "src", "indirect-code", "__ssr_subagents_approval__.tsx");
  const ssrRes = await Bun.build({
    entrypoints: [ssrEntry],
    target: "bun",
    format: "esm",
    plugins: [
      {
        name: "solid-ssr-subagent-approval",
        setup(build) {
          build.onResolve({ filter: /__ssr_subagents_approval__\.tsx$/ }, () => ({ path: ssrEntry }));
          build.onLoad({ filter: /__ssr_subagents_approval__\.tsx$/ }, async () => {
            const code = `
              import { renderToString } from "solid-js/web";
              import { BackgroundCtx } from "./ctx";
              import { ApprovalCard } from "./components/ApprovalCard";
              export function renderApprovalSsr(opts) {
                const bg = { sessionJobs: () => [] };
                return renderToString(() => (
                  <BackgroundCtx.Provider value={bg}>
                    <ApprovalCard
                      pendingApproval={() => opts.approval}
                      convWidthClass={() => "max-w-3xl"}
                      respondApproval={() => {}}
                      queueIndex={opts.queueIndex ? () => opts.queueIndex : undefined}
                      queueTotal={opts.queueTotal ? () => opts.queueTotal : undefined}
                      onInspectSession={opts.withInspect ? () => {} : undefined}
                    />
                  </BackgroundCtx.Provider>
                ));
              }
            `;
            const out = await transformAsync(code, {
              filename: ssrEntry,
              presets: [[solidPreset, { generate: "ssr", hydratable: false }]],
              babelrc: false,
              configFile: false,
            });
            return { contents: out?.code ?? code, loader: "js" };
          });
          build.onResolve({ filter: /^virtual:icons$/ }, () => ({
            path: "virtual:icons",
            namespace: "virtual-icons",
          }));
          build.onLoad({ filter: /.*/, namespace: "virtual-icons" }, () => ({
            contents: `
              export const registry = new Proxy({}, {
                get(_t, prop) {
                  if (typeof prop !== "string") return undefined;
                  return { width: 24, height: 24, body: '<g data-glyph="' + prop + '"></g>' };
                }
              });
              export const icons = registry;
              export default registry;
            `,
            loader: "js",
          }));
          build.onLoad({ filter: /\.css$/ }, () => ({ contents: "", loader: "js" }));
          build.onLoad({ filter: /\.(js|ts)x$/ }, async (args) => {
            if (args.path.endsWith("__ssr_subagents_approval__.tsx")) return undefined;
            const code = await readFile(args.path, "utf8");
            const out = await transformAsync(code, {
              filename: args.path,
              presets: [
                [solidPreset, { generate: "ssr", hydratable: false }],
                [tsPreset, { isTSX: true, allExtensions: true }],
              ],
              sourceMaps: false,
              babelrc: false,
              configFile: false,
            });
            return { contents: out?.code ?? code, loader: "js" };
          });
        },
      },
    ],
  });
  if (!ssrRes.success || ssrRes.outputs.length === 0) {
    throw new Error(`Failed to bundle SSR approval harness: ${JSON.stringify(ssrRes.logs)}`);
  }
  const ssrJs = await ssrRes.outputs[0]!.text();
  const ssrMod = await import(
    `data:text/javascript;base64,${Buffer.from(ssrJs, "utf8").toString("base64")}`
  );
  renderApprovalSsr = ssrMod.renderApprovalSsr;
});

describe("Subagent icons & non-hidden Lucide catalog hygiene", () => {
  test("all 11 Phase 1/2 multi-agent icons exist in SKILL_ICON_CATALOG and resolve non-hidden", () => {
    const lucideRaw = JSON.parse(
      readFileSync(path.join(ROOT, "node_modules/@iconify-json/lucide/icons.json"), "utf8"),
    ) as {
      icons: Record<string, { body: string; hidden?: boolean }>;
      aliases?: Record<string, { parent: string }>;
    };
    const isNonHidden = (name: string, seen = new Set<string>()): boolean => {
      if (seen.has(name)) return false;
      seen.add(name);
      const direct = lucideRaw.icons[name];
      if (direct) return !direct.hidden;
      const alias = lucideRaw.aliases?.[name];
      return alias?.parent ? isNonHidden(alias.parent, seen) : false;
    };

    const catalogIds = new Set(SKILL_ICON_CATALOG.map((i) => i.id));
    const required = [
      "lucide:git-fork",
      "lucide:hexagon",
      "lucide:waypoints",
      "lucide:panel-right-open",
      "lucide:panel-right-close",
      "lucide:folder-git-2",
      "lucide:at-sign",
      "lucide:hash",
      "lucide:play",
      "lucide:pause",
      "lucide:images",
    ];
    for (const id of required) {
      expect(catalogIds.has(id)).toBe(true);
      expect(isNonHidden(id.slice("lucide:".length))).toBe(true);
    }

    // Verify every lucide:* literal in new/updated subagent & swarm UI files is non-hidden
    const files = [
      "web/src/indirect-code/utils/subagentTools.ts",
      "web/src/indirect-code/components/tool/ToolSubagentBodies.tsx",
      "web/src/indirect-code/components/swarm/SwarmWorkerPreview.tsx",
      "web/src/indirect-code/components/swarm/SwarmPane.tsx",
      "web/src/indirect-code/components/swarm/SwarmMembersTab.tsx",
      "web/src/indirect-code/components/swarm/SwarmGraphTab.tsx",
      "web/src/indirect-code/components/composer/ToolbarContext.tsx",
      "web/src/indirect-code/components/ApprovalCard.tsx",
      "web/src/indirect-code/components/SessionSidebar.tsx",
    ];
    const invalid: string[] = [];
    for (const rel of files) {
      const src = readWeb(rel);
      for (const m of src.matchAll(/lucide:([a-z0-9-]+)/g)) {
        if (!isNonHidden(m[1]!)) invalid.push(`${rel}:lucide:${m[1]}`);
      }
    }
    expect(invalid).toEqual([]);
  });
});

describe("Session summary normalization & child filtering", () => {
  test("normalizeSession preserves kind, parentSessionId, subagentCount, and swarmSummary", () => {
    const parent = normalizeSession(
      {
        id: "s-parent",
        title: "Refactor auth",
        status: "running",
        createdAt: 1000,
        updatedAt: 2000,
        kind: "main",
        subagentCount: { running: 2, total: 3, needsYou: 1 },
        swarmSummary: { active: true, working: 3, total: 4, needsYou: 1, stalled: false },
      },
      "host-1",
    );
    expect(parent.kind).toBe("main");
    expect(parent.subagentCount).toEqual({ running: 2, total: 3, needsYou: 1 });
    expect(parent.swarmSummary).toEqual({
      active: true,
      working: 3,
      total: 4,
      needsYou: 1,
      stalled: false,
    });

    const child = normalizeSession(
      {
        id: "s-child",
        title: "Auth Auditor",
        status: "running",
        createdAt: 1000,
        updatedAt: 2000,
        session_kind: "subagent",
        parent_session_id: "s-parent",
        root_session_id: "s-root",
        swarm_id: "sw-1",
        agent_name: "Auth Auditor",
        agent_role: "explore",
        agent_profile: "subagent_explore",
        workspace_mode: "share",
        source_cwd: "/workspace/indirect",
        swarm_killed: false,
        depth: 1,
      },
      "host-1",
    );
    expect(child.kind).toBe("subagent");
    expect(child.parentSessionId).toBe("s-parent");
    expect(child.rootSessionId).toBe("s-root");
    expect(child.swarmId).toBe("sw-1");
    expect(child.agentName).toBe("Auth Auditor");
    expect(child.agentRole).toBe("explore");
    expect(child.agentProfile).toBe("subagent_explore");
    expect(child.workspaceMode).toBe("share");
    expect(child.sourceCwd).toBe("/workspace/indirect");
    expect(child.swarmKilled).toBe(false);
    expect(child.depth).toBe(1);
    expect(areSessionsEqual(child, { ...child, swarmKilled: true })).toBe(false);
    expect(areSessionsEqual(child, { ...child })).toBe(true);

    const updatedParent = {
      ...parent,
      subagentCount: { running: 1, total: 3, needsYou: 0 },
    };
    expect(areSessionsEqual(parent, updatedParent)).toBe(false);
    expect(areSessionsEqual(parent, { ...parent })).toBe(true);
  });
});

describe("updaters.ts delivery meta skipping", () => {
  test("skips meta.subagent_delivery and meta.swarm_delivery before ensureCarrier (no phantom bubbles)", () => {
    const normalized = normalizeSessionMessages([
      {
        id: "u1",
        role: "user",
        content: [{ type: "text", text: "Audit auth in parallel" }],
      },
      {
        id: "sub-fold",
        role: "user",
        meta: { subagent_delivery: true, subagent_session_id: "sub-1" },
        content: [
          { type: "tool_result", tool_use_id: "ghost-1", content: "<subagent_result>done</subagent_result>" },
        ],
      },
      {
        id: "swarm-fold",
        role: "user",
        meta: { swarm_delivery: "seq-42" },
        content: [{ type: "text", text: "[swarm] #42 arrived" }],
      },
      {
        id: "a1",
        role: "assistant",
        content: [{ type: "text", text: "Both subagents finished." }],
      },
    ]);

    expect(normalized).toHaveLength(2);
    expect(normalized[0]!.role).toBe("user");
    expect(normalized[1]!.role).toBe("assistant");
    expect(normalized[1]!.blocks).toEqual([{ type: "text", text: "Both subagents finished." }]);
  });
});

describe("subagentTools, DAEMON_BUILTIN_TOOLS, toolSummary, and specialTitle", () => {
  test("registers all 4 subagent tools as builtin 'other' tools with summaries & aggregate titles", () => {
    for (const name of ["invoke_subagent", "send_message", "await_subagents", "manage_subagents"] as const) {
      expect(DAEMON_BUILTIN_TOOLS).toContain(name);
      expect(isDaemonBuiltinTool(name)).toBe(true);
      expect(isSubagentToolName(name)).toBe(true);
      expect(toolCatOf(name)).toBe("other");
    }

    const invokeSum = toolSummary({
      call: {
        type: "tool_call",
        toolId: "c1",
        toolName: "invoke_subagent",
        toolArgs: JSON.stringify({ role: "Auth Auditor", agent: "explore", prompt: "Inspect auth" }),
      },
      result: { type: "tool_result", toolId: "c1", toolResult: '{"sessionId":"sub-1"}' },
    });
    expect(invokeSum).toEqual({
      icon: "lucide:git-fork",
      verb: "Delegated",
      target: "Auth Auditor",
      stat: "explore",
    });

    const msgSum = toolSummary({
      call: {
        type: "tool_call",
        toolId: "c2",
        toolName: "send_message",
        toolArgs: JSON.stringify({ sessionId: "sub-1", message: "Check JWT expiry too" }),
      },
      result: { type: "tool_result", toolId: "c2", toolDetails: { role: "Auth Auditor" }, toolResult: "ok" },
    });
    expect(msgSum.verb).toBe("Messaged");
    expect(msgSum.target).toBe("Auth Auditor");

    const title = specialTitle([
      { call: { type: "tool_call", toolId: "1", toolName: "invoke_subagent" } },
      { call: { type: "tool_call", toolId: "2", toolName: "invoke_subagent" } },
      { call: { type: "tool_call", toolId: "3", toolName: "send_message" } },
      { call: { type: "tool_call", toolId: "4", toolName: "await_subagents" } },
      { call: { type: "tool_call", toolId: "5", toolName: "manage_subagents" } },
    ]);
    // More than 3 distinct buckets caps to top 3 by count (tie-broken by canonical order)
    expect(title).toBe(
      "Delegated 2 subagents · Messaged 1 subagent · Awaited subagents",
    );
    expect(
      specialTitle([{ call: { type: "tool_call", toolId: "5", toolName: "manage_subagents" } }]),
    ).toBe("Managed subagents");
  });

  test("parses invoke/send/await/manage views and isolated workspace badges", () => {
    const live: SubagentInfo = {
      sessionId: "sub-auth",
      parentSessionId: "s-1",
      rootSessionId: "s-1",
      role: "Auth Auditor",
      agent: "explore",
      model: "claude-sonnet-4-6",
      workspaceMode: "share",
      workspacePath: "/cache/ic-sw/abc/auth",
      status: "running",
      currentTool: "grep",
      recentSteps: [
        { tool: "glob", summary: "auth/*.ts", status: "done" },
        { tool: "read", summary: "auth.ts", status: "done" },
        { tool: "grep", summary: "verifyToken", status: "running" },
        { tool: "bash", summary: "git log -1", status: "running" },
      ],
      startedAt: 10_000,
      updatedAt: 15_000,
      hasPendingApproval: true,
    };

    expect(extractSubagentSessionId({}, '{"sessionId":"sub-auth"}', undefined)).toBe("sub-auth");
    const inv = parseInvokeSubagentView(
      { role: "Auth Auditor", agent: "explore", prompt: "Audit JWT verification", workspace: "share" },
      '{"sessionId":"sub-auth"}',
      { sessionId: "sub-auth" },
      live,
      true,
      false,
    );
    expect(inv.sessionId).toBe("sub-auth");
    expect(inv.model).toBe("claude-sonnet-4-6");
    expect(inv.workspaceMode).toBe("share");
    expect(inv.recentSteps).toHaveLength(3); // capped to last 3 steps
    expect(inv.hasPendingApproval).toBe(true);

    expect(workspaceBadgeMeta("share")?.label).toBe("worktree");
    expect(workspaceBadgeMeta("branch")?.label).toBe("clone");
    expect(workspaceBadgeMeta("inherit")).toBeNull();

    const sendV = parseSendMessageView(
      { sessionId: "sub-auth", message: "Check refresh tokens" },
      "Delivered",
      undefined,
      live,
    );
    expect(sendV.role).toBe("Auth Auditor");
    expect(sendV.message).toBe("Check refresh tokens");

    const awaitV = parseAwaitSubagentsView(
      { sessionIds: ["sub-auth"], waitFor: "any", timeoutSeconds: 120 },
      "1 subagent finished",
      undefined,
      [live],
    );
    expect(awaitV.waitFor).toBe("any");
    expect(awaitV.matched).toHaveLength(1);

    const manageV = parseManageSubagentsView(
      { action: "list" },
      "1 running",
      undefined,
      [live],
    );
    expect(manageV.action).toBe("list");
    expect(manageV.matched).toHaveLength(1);

    expect(formatModelDisplayName("claude-sonnet-4-6")).toBe("Claude Sonnet 4.6");
    expect(formatModelDisplayName("anthropic/claude-opus-4-6")).toBe("Claude Opus 4.6");
    expect(formatModelDisplayName("claude-haiku-4-5")).toBe("Claude Haiku 4.5");
    expect(formatModelDisplayName("openai/gpt-5.4")).toBe("GPT-5.4");
    expect(formatModelDisplayName("google/gemini-2.5-pro")).toBe("Gemini 2.5 Pro");
    expect(
      formatModelDisplayName("claude-sonnet-4-6", undefined, [
        { id: "anthropic/claude-sonnet-4-6", name: "Claude Sonnet 4.6" },
      ]),
    ).toBe("Claude Sonnet 4.6");
  });
});

describe("useSubagents reactive state, FIFO approvals, and commands", () => {
  test("hydrates, updates, queues child approvals FIFO, routes responses to child sessionId, and sends cancel/steer", async () => {
    await new Promise<void>((resolve, reject) => {
      clientMod.createRoot((dispose) => {
        try {
          const sent: DaemonCommand[] = [];
          const toasts: Array<{ msg: string; kind?: string }> = [];
          const [activeSid, setActiveSid] = clientMod.createSignal("parent-1");

          const sub = clientMod.createSubagents({
            send: (p) => sent.push(p),
            isOpen: () => true,
            getSessionId: activeSid,
            toast: (msg, kind) => toasts.push({ msg, kind }),
          });

          // 1. Hydrate from session_data.subagents
          sub.noteSessionSubagents("parent-1", [
            {
              sessionId: "sub-1",
              parentSessionId: "parent-1",
              rootSessionId: "parent-1",
              role: "Auth Auditor",
              agent: "explore",
              status: "running",
              startedAt: 1000,
              updatedAt: 1000,
            },
          ]);
          expect(sub.activeSubagents()).toHaveLength(1);
          expect(sub.runningCount()).toBe(1);
          expect(sub.isKnownChildSession("sub-1")).toBe(true);

          // 2. Register second subagent live
          sub.noteSubagentEvent({
            type: "subagent_registered",
            sessionId: "parent-1",
            subagent: {
              sessionId: "sub-2",
              parentSessionId: "parent-1",
              rootSessionId: "parent-1",
              role: "Test Writer",
              agent: "general",
              workspaceMode: "share",
              status: "running",
              startedAt: 2000,
              updatedAt: 2000,
            },
          });
          expect(sub.activeSubagents()).toHaveLength(2);
          expect(sub.runningCount()).toBe(2);

          // 3. Non-child approval returns false (passes through to parent transcript)
          const parentHandled = sub.noteChildApprovalRequest({
            type: "tool_approval_request",
            sessionId: "parent-1",
            callId: "call-parent",
            tool: "bash",
            args: { command: "ls" },
          });
          expect(parentHandled).toBe(false);

          // 4. Child approvals queue in FIFO order
          expect(
            sub.noteChildApprovalRequest({
              type: "tool_approval_request",
              sessionId: "sub-1",
              parentSessionId: "parent-1",
              rootSessionId: "parent-1",
              agentName: "Auth Auditor",
              agentRole: "explore",
              source: "subagent",
              callId: "call-c1",
              tool: "bash",
              args: { command: "git log -n 5" },
            }),
          ).toBe(true);
          expect(
            sub.noteChildApprovalRequest({
              type: "tool_approval_request",
              sessionId: "sub-2",
              parentSessionId: "parent-1",
              rootSessionId: "parent-1",
              agentName: "Test Writer",
              agentRole: "general",
              source: "subagent",
              callId: "call-c2",
              tool: "write",
              args: { path: "test/auth.test.ts", content: "test()" },
            }),
          ).toBe(true);

          expect(sub.pendingChildApprovals().map((a) => a.callId)).toEqual(["call-c1", "call-c2"]);
          expect(sub.needsYouCount()).toBe(2);
          expect(sub.subagentById("sub-1")?.hasPendingApproval).toBe(true);

          // 5. Deny head with feedback -> routes directly to sub-1!
          const head1 = sub.pendingChildApprovals()[0]!;
          sub.respondChildApproval(head1, "deny", false, undefined, "Use read instead of bash");
          expect(sent.at(-1)).toMatchObject({
            type: "tool_approval_response",
            sessionId: "sub-1",
            callId: "call-c1",
            approved: false,
            always: false,
            decision: "deny",
            feedback: "Use read instead of bash",
          });
          expect(sub.pendingChildApprovals().map((a) => a.callId)).toEqual(["call-c2"]);
          expect(sub.subagentById("sub-1")?.hasPendingApproval).toBe(false);

          // Late replay of call-c1 is ignored
          sub.noteChildApprovalRequest({
            type: "tool_approval_request",
            sessionId: "sub-1",
            parentSessionId: "parent-1",
            rootSessionId: "parent-1",
            callId: "call-c1",
            tool: "bash",
            args: {},
          });
          expect(sub.pendingChildApprovals().map((a) => a.callId)).toEqual(["call-c2"]);

          // 6. Cancel & Steer commands + ACK resolution
          const cancelP = sub.cancelSubagent("sub-2", { kill: true });
          const cancelCmd = sent.at(-1) as any;
          expect(cancelCmd.type).toBe("cancel_subagent");
          expect(cancelCmd.sessionId).toBe("parent-1");
          expect(cancelCmd.childSessionId).toBe("sub-2");
          expect(cancelCmd.kill).toBe(true);
          sub.noteActionResult({ requestId: cancelCmd.requestId, ok: true });

          const steerP = sub.steerSubagent("sub-1", "Check OAuth scopes too");
          const steerCmd = sent.at(-1) as any;
          expect(steerCmd.type).toBe("steer_subagent");
          expect(steerCmd.sessionId).toBe("parent-1");
          expect(steerCmd.childSessionId).toBe("sub-1");
          expect(steerCmd.message).toBe("Check OAuth scopes too");
          sub.noteActionResult({ requestId: steerCmd.requestId, ok: false, error: "Child busy" });

          const cancelAllP = sub.cancelAllSubagents();
          const cancelAllCmd = sent.at(-1) as any;
          expect(cancelAllCmd.type).toBe("cancel_subagents");
          expect(cancelAllCmd.sessionId).toBe("parent-1");
          sub.noteActionResult({ requestId: cancelAllCmd.requestId, ok: true });

          // 7. Finish clears dangling child approvals & updates status
          sub.noteSubagentEvent({
            type: "subagent_finished",
            sessionId: "parent-1",
            subagent: {
              sessionId: "sub-2",
              parentSessionId: "parent-1",
              rootSessionId: "parent-1",
              role: "Test Writer",
              agent: "general",
              status: "cancelled",
              startedAt: 2000,
              updatedAt: 5000,
              finishedAt: 5000,
            },
          });
          expect(sub.pendingChildApprovals()).toHaveLength(0);
          expect(sub.runningCount()).toBe(1);

          // 8. Switch active parent session isolates lists cleanly
          setActiveSid("parent-2");
          expect(sub.activeSubagents()).toHaveLength(0);
          setActiveSid("parent-1");
          sub.purgeSession("parent-1");
          expect(sub.activeSubagents()).toHaveLength(0);

          Promise.all([cancelP, steerP, cancelAllP])
            .then(([cOk, sOk, allOk]) => {
              expect(cOk).toBe(true);
              expect(sOk).toBe(false);
              expect(allOk).toBe(true);
              expect(toasts).toEqual([{ msg: "Child busy", kind: "err" }]);
              dispose();
              resolve();
            })
            .catch((err) => {
              dispose();
              reject(err);
            });
        } catch (err) {
          dispose();
          reject(err);
        }
      });
    });
  });
});

describe("useChildInspector isolation & subscribe/unsubscribe lifecycle", () => {
  test("intercepts inspected-child frames without touching active session and unsubscribes on close/switch", () => {
    clientMod.createRoot((dispose) => {
      const sent: DaemonCommand[] = [];
      const [activeSid, setActiveSid] = clientMod.createSignal("parent-1");

      const inspector = clientMod.createChildInspector({
        send: (p) => sent.push(p),
        isOpen: () => true,
        getActiveSessionId: activeSid,
      });

      inspector.inspect("sub-1");
      expect(inspector.open()).toBe(true);
      expect(inspector.inspectedSessionId()).toBe("sub-1");
      expect(sent[0]).toEqual({ type: "subscribe_session", sessionId: "sub-1" });
      expect(sent[1]?.type).toBe("get_session");
      expect((sent[1] as any).sessionId).toBe("sub-1");
      const reqId = (sent[1] as any).requestId as string;
      expect(inspector.pendingFetchIds.has(reqId)).toBe(true);

      // Parent session_data MUST NOT be intercepted
      const parentConsumed = inspector.handleMessage({
        type: "session_data",
        requestId: "parent-req",
        sessionId: "parent-1",
        session: { id: "parent-1", messages: [] },
      } as DaemonMessage);
      expect(parentConsumed).toBe(false);

      // Inspected child session_data IS intercepted
      const childConsumed = inspector.handleMessage({
        type: "session_data",
        requestId: reqId,
        sessionId: "sub-1",
        session: {
          id: "sub-1",
          status: "running",
          messages: [
            { id: "m0", role: "user", content: [{ type: "text", text: "Audit auth.ts" }] },
          ],
        },
      } as DaemonMessage);
      expect(childConsumed).toBe(true);
      expect(inspector.pendingFetchIds.has(reqId)).toBe(false);
      expect(inspector.status()).toBe("running");
      expect(inspector.messages()).toHaveLength(1);

      // Live streaming agent_event for inspected child IS intercepted
      expect(
        inspector.handleMessage({
          type: "agent_event",
          sessionId: "sub-1",
          event: { type: "text_delta", delta: "Found 2 JWT checks." },
        } as DaemonMessage),
      ).toBe(true);
      expect(inspector.messages()).toHaveLength(2);
      expect(inspector.renderBlocks().length).toBeGreaterThanOrEqual(2);

      // Parent agent_event is NOT intercepted
      expect(
        inspector.handleMessage({
          type: "agent_event",
          sessionId: "parent-1",
          event: { type: "text_delta", delta: "Parent reply" },
        } as DaemonMessage),
      ).toBe(false);

      // Switching inspected child unsubscribes sub-1 first
      inspector.inspect("sub-2");
      expect(sent.some((c) => c.type === "unsubscribe_session" && c.sessionId === "sub-1")).toBe(true);
      expect(sent.some((c) => c.type === "subscribe_session" && c.sessionId === "sub-2")).toBe(true);
      const sub2ReqId = (sent.at(-1) as any).requestId as string;

      // If sub-2 becomes the active full-screen session, inspector MUST still mirror frames
      // (clearing loading so preview never strands on "Loading…") while returning false
      // so transcript ALSO processes them, and close() MUST NOT unsubscribe active full-screen.
      setActiveSid("sub-2");
      expect(
        inspector.handleMessage({
          type: "session_data",
          requestId: sub2ReqId,
          sessionId: "sub-2",
          session: {
            id: "sub-2",
            status: "running",
            messages: [{ id: "m-fs-1", role: "assistant", content: [{ type: "text", text: "Mirrored live" }] }],
          },
        } as DaemonMessage),
      ).toBe(false);
      expect(inspector.pendingFetchIds.has(sub2ReqId)).toBe(false);
      expect(inspector.loading()).toBe(false);
      expect(inspector.messages().length).toBe(1);
      expect(
        inspector.handleMessage({
          type: "agent_event",
          sessionId: "sub-2",
          event: { type: "text_delta", delta: " + delta" },
        } as DaemonMessage),
      ).toBe(false);
      expect(inspector.messages()[0]?.blocks[0]?.text).toContain("Mirrored live + delta");

      const unsubCountBeforeClose = sent.filter(
        (c) => c.type === "unsubscribe_session" && c.sessionId === "sub-2",
      ).length;
      inspector.close();
      expect(
        sent.filter((c) => c.type === "unsubscribe_session" && c.sessionId === "sub-2").length,
      ).toBe(unsubCountBeforeClose);
      expect(inspector.open()).toBe(false);
      expect(inspector.messages()).toHaveLength(0);

      // When closing a non-active preview, it unsubscribes cleanly
      setActiveSid("parent-1");
      inspector.inspect("sub-3");
      inspector.close();
      expect(sent.at(-1)).toEqual({ type: "unsubscribe_session", sessionId: "sub-3" });

      dispose();
    });
  });
});

describe("useTurnNotify child suppression & approval parent routing", () => {
  test("suppresses child session_status/agent_event while forwarding child tool_approval_request under parent", () => {
    const toasts: string[] = [];
    const opened: Array<{ hostId: string; sessionId: string }> = [];
    let sounds = 0;

    const notify = createTurnNotify({
      hosts: () => [{ id: "h1", name: "Workstation", hostname: "ws" } as any],
      sessions: () => [
        { id: "parent-1", hostId: "h1", title: "Ship Phase 1", options: { mode: "agentic" } },
      ],
      toast: (m) => toasts.push(m),
      onOpenSession: (hostId, sessionId) => opened.push({ hostId, sessionId }),
      activeHostId: () => "h1",
      activeSessionId: () => "other-session",
      isActivelyViewingSession: () => false,
      isChildSession: (_h, sid) => sid === "sub-known",
      playSound: () => {
        sounds++;
      },
    });

    // 1. Child turn with parentSessionId / sessionKind stays 100% silent
    expect(
      notify.noteMessage({
        type: "session_status",
        hostId: "h1",
        sessionId: "sub-1",
        parentSessionId: "parent-1",
        sessionKind: "subagent",
        status: "running",
      } as DaemonMessage),
    ).toBe(false);
    expect(
      notify.noteMessage({
        type: "session_status",
        hostId: "h1",
        sessionId: "sub-1",
        parentSessionId: "parent-1",
        sessionKind: "subagent",
        status: "idle",
      } as DaemonMessage),
    ).toBe(false);
    // Known child without envelope fields also stays silent
    expect(
      notify.noteMessage({
        type: "session_status",
        hostId: "h1",
        sessionId: "sub-known",
        status: "running",
      } as DaemonMessage),
    ).toBe(false);
    expect(
      notify.noteMessage({
        type: "session_status",
        hostId: "h1",
        sessionId: "sub-known",
        status: "idle",
      } as DaemonMessage),
    ).toBe(false);
    expect(toasts).toEqual([]);
    expect(sounds).toBe(0);

    // 2. Child tool_approval_request routes under parent session with agent provenance
    expect(
      notify.noteMessage({
        type: "tool_approval_request",
        hostId: "h1",
        sessionId: "sub-1",
        parentSessionId: "parent-1",
        rootSessionId: "parent-1",
        agentName: "Auth Auditor",
        source: "subagent",
        callId: "call-child-approve",
        tool: "bash",
        args: {},
      } as DaemonMessage),
    ).toBe(true);
    expect(toasts).toEqual(["Approval needed: Auth Auditor · Ship Phase 1"]);
    expect(sounds).toBe(1);
    expect(opened).toEqual([]);
    notify.dispose();
  });
});

describe("ApprovalCard child provenance SSR & useTranscript pa.sessionId routing", () => {
  test("ApprovalCard renders child provenance chip, 1 of N queue pill, Open button (parent only), and denial note toggle", () => {
    const approval: PendingApproval = {
      callId: "call-sub-1",
      sessionId: "sub-auth",
      parentSessionId: "parent-1",
      rootSessionId: "parent-1",
      agentName: "Auth Auditor",
      agentRole: "explore",
      source: "subagent",
      tool: "bash",
      args: JSON.stringify({ command: "git diff HEAD~1" }),
      canAllowSession: true,
      canAllowAlways: true,
    };
    const html = renderApprovalSsr({
      queueIndex: 1,
      queueTotal: 3,
      withInspect: true,
      approval,
    });
    expect(html).toContain("data-approval-provenance");
    expect(html).toContain("Subagent · Auth Auditor");
    expect(html).toContain("data-approval-queue");
    expect(html).toContain("1 of 3");
    expect(html).toContain('data-action="approval-inspect"');
    expect(html).toContain(">Open<");
    expect(html).not.toContain(">Inspect<");
    expect(html).toContain('data-action="approval-toggle-note"');
    expect(html).toContain('data-approval-session="sub-auth"');
    // Whisper-quiet design system hygiene
    expect(html).not.toContain("font-semibold");
    expect(html).not.toContain("font-bold");
    expect(html).not.toContain("bg-warning-subtle");

    // Full-screen child view omits redundant Open button
    const childHtml = renderApprovalSsr({
      withInspect: false,
      approval,
    });
    expect(childHtml).toContain("data-approval-provenance");
    expect(childHtml).not.toContain('data-action="approval-inspect"');
  });

  test("useTranscript.respondApproval threads pa.sessionId and optional feedback", () => {
    const prevRaf = (globalThis as any).requestAnimationFrame;
    const prevCancelRaf = (globalThis as any).cancelAnimationFrame;
    const prevDoc = (globalThis as any).document;
    (globalThis as any).requestAnimationFrame = () => 1;
    (globalThis as any).cancelAnimationFrame = () => {};
    if (prevDoc === undefined) {
      (globalThis as any).document = {
        addEventListener: () => {},
        removeEventListener: () => {},
        visibilityState: "visible",
      };
    }
    try {
      clientMod.createRoot((dispose) => {
        const sent: DaemonCommand[] = [];
        const t = clientMod.createTranscript({
          send: (p) => sent.push(p),
          isOpen: () => true,
          getSessionId: () => "parent-1",
          getHostId: () => "h1",
          toast: () => {},
          showChoice: async () => null,
          onTurnIdle: () => {},
          onUsageContext: () => {},
        });

        t.noteApprovalRequest({
          type: "tool_approval_request",
          callId: "call-routed",
          sessionId: "sub-override",
          parentSessionId: "parent-1",
          tool: "bash",
          args: {},
        });
        t.respondApproval("deny", false, undefined, "Skip destructive step");
        expect(sent.at(-1)).toMatchObject({
          type: "tool_approval_response",
          sessionId: "sub-override",
          callId: "call-routed",
          approved: false,
          decision: "deny",
          feedback: "Skip destructive step",
        });

        t.showQuestion({
          id: "q-child",
          sessionId: "sub-override",
          questions: [{ header: "Scope", question: "Continue?", options: [{ label: "Yes" }] }],
        });
        t.answerQuestion([["Yes"]]);
        expect(sent.at(-1)).toMatchObject({
          type: "question_response",
          sessionId: "sub-override",
          questionId: "q-child",
          answers: [["Yes"]],
        });

        dispose();
      });
    } finally {
      if (prevRaf === undefined) delete (globalThis as any).requestAnimationFrame;
      else (globalThis as any).requestAnimationFrame = prevRaf;
      if (prevCancelRaf === undefined) delete (globalThis as any).cancelAnimationFrame;
      else (globalThis as any).cancelAnimationFrame = prevCancelRaf;
      if (prevDoc === undefined) delete (globalThis as any).document;
      else (globalThis as any).document = prevDoc;
    }
  });

  test("projectNavLayers registers child-session layer and invokes returnToParentSession on pop", () => {
    let returned = false;
    const layers = projectNavLayers(
      {
        hostsCount: 1,
        hasPairingData: false,
        overlaySidebar: false,
        updating: false,
        sidebarOpen: true,
        historyView: false,
        selectionMode: false,
        renamingId: null,
        editingMsgIdx: null,
        editingQueueId: null,
        childSessionOpen: true,
        fullscreenWidget: false,
        showConfigModal: false,
        showNewProjectModal: false,
        folderNavDepth: 0,
        showPairModal: false,
        hasPreviewFile: false,
        showPreviewSlicer: false,
        hasChoiceModal: false,
        hasConfirmModal: false,
        modeMenuOpen: false,
        accessMenuOpen: false,
        hostMenuOpen: false,
        newProjectMenuOpen: false,
        addContextOpen: false,
        isMobile: false,
        addContextSubView: "main",
        effortMenuOpen: false,
        modelMenuOpen: false,
        modelFromEffort: false,
        projectMenuOpen: false,
        usageOpen: false,
        hasSessionMenu: false,
        hasProjectMenu: false,
        mentionsOpen: false,
        editMentionsOpen: false,
        slashOpen: false,
      },
      {
        clearPairingData: () => {},
        openSidebar: () => {},
        closeSidebar: () => {},
        closeHistoryView: () => {},
        openHistoryView: () => {},
        exitSelectionMode: () => {},
        cancelRename: () => {},
        cancelEditMsg: () => {},
        cancelEditQueue: () => {},
        returnToParentSession: () => {
          returned = true;
        },
        closeFullscreenWidget: () => {},
        closeSettingsModal: () => true,
        openSettingsModal: () => true,
        closeNewProjectModal: () => {},
        stepBackNewProjectFolder: () => {},
        closePairModal: () => {},
        closePreviewModal: () => {},
        closePreviewSlicer: () => {},
        cancelChoiceModal: () => {},
        cancelConfirmModal: () => {},
        closeModeMenu: () => {},
        closeAccessMenu: () => {},
        closeHostMenu: () => {},
        closeNewProjectMenu: () => {},
        closeAddContextMenu: () => {},
        setAddContextSubView: () => {},
        closeEffortMenu: () => {},
        closeModelMenu: () => {},
        closeModelAndEffortMenus: () => {},
        stepBackModelToEffort: () => {},
        closeProjectPickerMenu: () => {},
        closeUsageMenu: () => {},
        closeSessionContextMenu: () => {},
        closeProjectActionsMenu: () => {},
        dismissMentions: () => {},
        dismissEditMentions: () => {},
        dismissSlash: () => {},
      },
    );
    expect(layers.map((l) => l.key)).toContain("child-session");
    layers.find((l) => l.key === "child-session")?.pop();
    expect(returned).toBe(true);
  });

  test("createSessionOptions preserves internal child profile skill and never pollutes draft lastLocalSelection", () => {
    clientMod.createRoot((dispose) => {
      const sent: DaemonCommand[] = [];
      const [sid, setSid] = clientMod.createSignal("parent-1");
      const [isChild, setIsChild] = clientMod.createSignal(false);
      const savedSkills = {
        build: {
          name: "build",
          displayName: "Build",
          description: "Build",
          body: "",
          enabled: true,
          base: true,
          mode: "agentic" as const,
          usable: "deny" as const,
        },
        security_audit: {
          name: "security_audit",
          displayName: "Security Audit",
          description: "Audit",
          body: "",
          enabled: true,
          base: false,
          mode: "agentic" as const,
          usable: "ask" as const,
        },
        subagent_explore: {
          name: "subagent_explore",
          displayName: "Explore",
          description: "Explore",
          body: "",
          enabled: true,
          base: false,
          mode: "agentic" as const,
          usable: "never" as const,
        },
      };

      const opts = clientMod.createSessionOptions({
        send: (p) => sent.push(p),
        getSessionId: sid,
        isChildSession: isChild,
        getDefaultAccess: () => "ask",
        getSkill: (name) => (savedSkills as Record<string, any>)[name],
        getSkillCatalog: () => savedSkills as any,
        isSkillsLoaded: () => true,
        listBaseSkills: () => ["build"],
        getAllBaseSkills: () => new Set(["build"]),
      });

      // Configure parent session first so lastLocalSelection records parent's model/effort
      opts.setActiveModel("anthropic/claude-opus-4-6");
      opts.setEffort("high");
      opts.configureSession();
      expect(opts.getLastLocalSelection()?.model).toBe("anthropic/claude-opus-4-6");
      expect(opts.getLastLocalSelection()?.effort).toBe("high");

      // Enter child subagent view
      setSid("sub-1");
      setIsChild(true);
      opts.applyOptions({
        effort: "medium",
        mode: "agentic",
        skills: [{ name: "subagent_explore" }],
        access: "ask",
      });
      opts.applySessionSkills({
        subagent_explore: { priority: 0, active: true, usable: "never" },
      });

      // Must NOT inject "build" when applying or syncing add-on skills
      expect(opts.selectedSkills()).toEqual(["subagent_explore"]);
      opts.syncSkills(["subagent_explore", "security_audit"]);
      expect(opts.selectedSkills()).toEqual(["subagent_explore", "security_audit"]);
      const skillCmd = sent.find((c) => c.type === "update_skills" && c.sessionId === "sub-1") as any;
      expect(skillCmd).toBeTruthy();
      expect(skillCmd.order).toEqual(["subagent_explore", "security_audit"]);
      expect(skillCmd.set?.security_audit?.active).toBe(true);
      expect(skillCmd.set?.build).toBeUndefined();

      // Changing model/effort on child MUST send configure_session for sub-1 AND NOT overwrite lastLocalSelection
      opts.setActiveModel("openai/gpt-5.4");
      opts.setEffort("low");
      opts.configureSession();
      const cfgCmd = sent.find((c) => c.type === "configure_session" && c.sessionId === "sub-1") as any;
      expect(cfgCmd?.model).toBe("openai/gpt-5.4");
      expect(cfgCmd?.options?.effort).toBe("low");
      expect(opts.getLastLocalSelection()?.model).toBe("anthropic/claude-opus-4-6");
      expect(opts.getLastLocalSelection()?.effort).toBe("high");

      dispose();
    });
  });

  test("normalizeSession & normalizeSubagentInfo preserve subagentKilled / killed flags and frontend guards hide mutable/fork actions", () => {
    const killedSess = normalizeSession(
      {
        id: "sub-killed-1",
        kind: "subagent",
        parentSessionId: "parent-1",
        subagent_killed: true,
      },
      "host-1",
    );
    expect(killedSess.subagentKilled).toBe(true);

    const killedInfo = clientMod.normalizeSubagentInfo({
      sessionId: "sub-killed-1",
      parentSessionId: "parent-1",
      status: "cancelled",
      killed: true,
    });
    expect(killedInfo?.killed).toBe(true);

    const transcriptSrc = readWeb("web/src/indirect-code/components/TranscriptView.tsx");
    expect(transcriptSrc).toContain("showFork={!isChildView() && !isKilledChild()}");
    expect(transcriptSrc).toContain("showEdit={!isKilledChild()}");
    expect(transcriptSrc).toContain("showRegenerate={!isKilledChild()}");

    const composerSrc = readWeb("web/src/indirect-code/components/Composer.tsx");
    expect(composerSrc).toContain("isKilledSubagent");
    expect(composerSrc).toContain("This subagent was killed — transcript is read-only");
    expect(composerSrc).toContain('${collapsed() || isKilledChild() ? " pb-3" : ""}');

    const bannersSrc = readWeb("web/src/indirect-code/components/composer/StatusBanners.tsx");
    expect(bannersSrc).toContain("subagentKilled");
    expect(bannersSrc).toContain("useIsKilledChild");
    expect(bannersSrc).toContain("workspaceBlocked: s.workspaceBlocked() || isKilledChild()");

    const queueSrc = readWeb("web/src/indirect-code/components/QueueCard.tsx");
    expect(queueSrc).toContain("useIsKilledChild");
    expect(queueSrc).toContain("readOnly={isKilledChild()}");

    const sidebarSrc = readWeb("web/src/indirect-code/components/WorkspaceSidebar.tsx");
    expect(sidebarSrc).toContain("liveSubagentCount:");
    expect(sidebarSrc).not.toContain("if (sess.id !== rootSid) return undefined;");

    const pageSrc = readWeb("web/src/indirect-code/IndirectCodePage.tsx");
    expect(pageSrc).toContain("childInspector.resubscribe();");
    expect(pageSrc).toContain('[seededProfile]: { priority: 0, active: true, usable: "inherit" }');
    expect(pageSrc).toContain("swarm.swarmOf(id)");
    expect(pageSrc).toContain('isChild() ? "hidden sm:flex" : "flex"');
    expect(pageSrc).toContain('childSubRunning() ? "hidden sm:inline-flex" : "inline-flex"');
    expect(pageSrc).toContain("isChildView: () => isChildView()");
    expect(pageSrc).toContain("if (transcript.forkAckMatches(msg))");
    expect(pageSrc).toContain("const subHandled = subagents.noteApprovalResolved(msg.sessionId, msg.callId, msg.error);");
    expect(pageSrc).toContain("transcript.noteApprovalResolved(msg.sessionId, msg.callId, subHandled ? undefined : msg.error);");
  });

  const withMockBrowserGlobals = async <T,>(fn: () => T | Promise<T>): Promise<T> => {
    const prevRaf = (globalThis as any).requestAnimationFrame;
    const prevCancelRaf = (globalThis as any).cancelAnimationFrame;
    const prevDoc = (globalThis as any).document;
    (globalThis as any).requestAnimationFrame = () => 1;
    (globalThis as any).cancelAnimationFrame = () => {};
    if (prevDoc === undefined) {
      (globalThis as any).document = {
        addEventListener: () => {},
        removeEventListener: () => {},
        visibilityState: "visible",
      };
    }
    try {
      return await fn();
    } finally {
      if (prevRaf === undefined) delete (globalThis as any).requestAnimationFrame;
      else (globalThis as any).requestAnimationFrame = prevRaf;
      if (prevCancelRaf === undefined) delete (globalThis as any).cancelAnimationFrame;
      else (globalThis as any).cancelAnimationFrame = prevCancelRaf;
      if (prevDoc === undefined) delete (globalThis as any).document;
      else (globalThis as any).document = prevDoc;
    }
  };

  test("createTranscript omits fork choice on live child edit/regenerate and resets forking on error", async () => {
    await withMockBrowserGlobals(
      () =>
        new Promise<void>((resolve, reject) => {
          clientMod.createRoot((dispose) => {
            void (async () => {
              try {
                const sent: DaemonCommand[] = [];
                const choiceCalls: { title: string; options: { id: string; label: string; primary?: boolean }[] }[] = [];
                let nextChoice: string | null = "resend";
                const [isChild, setIsChild] = clientMod.createSignal(true);
                const [sid, setSid] = clientMod.createSignal("sub-live-1");

                const tr = clientMod.createTranscript({
                  send: (p) => sent.push(p),
                  isOpen: () => true,
                  getSessionId: sid,
                  isChildView: isChild,
                  getHostId: () => "host-1",
                  toast: () => {},
                  showChoice: async (o) => {
                    choiceCalls.push({ title: o.title, options: o.options });
                    return nextChoice;
                  },
                  onTurnIdle: () => {},
                  onUsageContext: () => {},
                });

                tr.applySnapshot("sub-live-1", {
                  id: "sub-live-1",
                  status: "idle",
                  kind: "subagent",
                  parentSessionId: "parent-1",
                  rootSessionId: "parent-1",
                  messages: [
                    { id: "m0", role: "user", turnIndex: 1, content: [{ type: "text", text: "Initial task" }] },
                    { id: "m1", role: "assistant", turnIndex: 1, content: [{ type: "text", text: "Initial reply" }] },
                  ],
                });

                // Regenerate on live child: MUST omit "fork", make "Discard & regenerate" primary, and send discard_and_resend
                await tr.regenerateMsg(1, () => "claude-sonnet-4-6");
                expect(choiceCalls).toHaveLength(1);
                expect(choiceCalls[0]!.options.map((o) => o.id)).toEqual(["resend"]);
                expect(choiceCalls[0]!.options[0]!.primary).toBe(true);
                expect(choiceCalls[0]!.options[0]!.label).toBe("Discard & regenerate");
                expect(sent.some((c) => c.type === "discard_and_resend" && c.sessionId === "sub-live-1")).toBe(true);
                expect(sent.some((c) => c.type === "fork_and_resend" || c.type === "fork_session")).toBe(false);

                // Reset status to idle and test Edit on live child
                tr.setSessionStatus("idle");
                sent.length = 0;
                const userMsg = tr.messages()[0]!;
                tr.startEditMsg(0, userMsg);
                tr.updateEditingMsgText("Updated task");
                await tr.saveEditMsg(0, userMsg, () => "claude-sonnet-4-6");
                expect(choiceCalls).toHaveLength(2);
                expect(choiceCalls[1]!.options.map((o) => o.id)).toEqual(["resend"]);
                expect(choiceCalls[1]!.options[0]!.primary).toBe(true);
                expect(choiceCalls[1]!.options[0]!.label).toBe("Discard & resend");
                expect(sent.some((c) => c.type === "discard_and_resend" && c.sessionId === "sub-live-1")).toBe(true);
                expect(sent.some((c) => c.type === "fork_session")).toBe(false);

                // Direct forkMessage on child view is a no-op
                sent.length = 0;
                tr.setSessionStatus("idle");
                tr.forkMessage({ kind: "msg", id: "b1", msg: tr.messages()[1]! } as any);
                expect(sent).toHaveLength(0);
                expect(tr.forking()).toBe(false);

                // Main session still offers "fork" as primary AND clearForkRequest + setForking(false) recovers from error
                setIsChild(false);
                setSid("parent-1");
                tr.applySnapshot("parent-1", {
                  id: "parent-1",
                  status: "idle",
                  kind: "main",
                  messages: [
                    { id: "pm0", role: "user", turnIndex: 1, content: [{ type: "text", text: "Parent task" }] },
                    { id: "pm1", role: "assistant", turnIndex: 1, content: [{ type: "text", text: "Parent reply" }] },
                  ],
                });
                nextChoice = "fork";
                await tr.regenerateMsg(1, () => "claude-sonnet-4-6");
                expect(choiceCalls).toHaveLength(3);
                expect(choiceCalls[2]!.options.map((o) => o.id)).toEqual(["fork", "resend"]);
                expect(choiceCalls[2]!.options[0]!.primary).toBe(true);
                expect(tr.forking()).toBe(true);
                const forkReqId = tr.forkRequestId();
                expect(forkReqId).toBeTruthy();
                expect(tr.forkAckMatches({ requestId: forkReqId, sessionId: "parent-1", hostId: "host-1" })).toBe(true);
                tr.clearForkRequest();
                tr.setForking(false);
                expect(tr.forking()).toBe(false);
                expect(tr.forkAckMatches({ requestId: forkReqId, sessionId: "parent-1", hostId: "host-1" })).toBe(false);

                dispose();
                resolve();
              } catch (err) {
                dispose();
                reject(err);
              }
            })();
          });
        }),
    );
  });

  test("session_data.pendingApproval defensively inherits child provenance for subagent and swarm_worker", async () => {
    await withMockBrowserGlobals(() => {
      clientMod.createRoot((dispose) => {
        const tr = clientMod.createTranscript({
          send: () => {},
          isOpen: () => true,
          getSessionId: () => "sub-1",
          getHostId: () => "host-1",
          toast: () => {},
          showChoice: async () => null,
          onTurnIdle: () => {},
          onUsageContext: () => {},
        });

        // Bare pendingApproval on subagent snapshot -> inherits all child provenance fields
        tr.applySnapshot("sub-1", {
          id: "sub-1",
          kind: "subagent",
          parentSessionId: "parent-1",
          rootSessionId: "parent-1",
          title: "Auth Auditor",
          agentRole: "explore",
          status: "running",
          messages: [],
          pendingApproval: {
            callId: "call-bare-sub",
            tool: "bash",
            args: { command: "git status" },
          },
        });
        const subPa = tr.pendingApproval();
        expect(subPa?.callId).toBe("call-bare-sub");
        expect(subPa?.sessionId).toBe("sub-1");
        expect(subPa?.parentSessionId).toBe("parent-1");
        expect(subPa?.rootSessionId).toBe("parent-1");
        expect(subPa?.agentName).toBe("Auth Auditor");
        expect(subPa?.agentRole).toBe("explore");
        expect(subPa?.source).toBe("subagent");

        // Bare pendingApproval on swarm_worker snapshot -> inherits source: "swarm"
        const swarmPa = clientMod.normalizePendingApproval(
          { callId: "call-bare-sw", tool: "write", args: { path: "a.ts" } },
          {
            id: "conv-ui-author",
            kind: "swarm_worker",
            parentSessionId: "coord-1",
            rootSessionId: "coord-1",
            agentName: "ui-author",
            agentRole: "worker",
          },
        );
        expect(swarmPa?.sessionId).toBe("conv-ui-author");
        expect(swarmPa?.parentSessionId).toBe("coord-1");
        expect(swarmPa?.rootSessionId).toBe("coord-1");
        expect(swarmPa?.agentName).toBe("ui-author");
        expect(swarmPa?.agentRole).toBe("worker");
        expect(swarmPa?.source).toBe("swarm");

        // Main session snapshot MUST NOT fabricate child provenance
        const mainPa = clientMod.normalizePendingApproval(
          { callId: "call-main", tool: "bash", args: { command: "ls" } },
          { id: "main-1", kind: "main", title: "Main chat" },
        );
        expect(mainPa?.source).toBeUndefined();
        expect(mainPa?.parentSessionId).toBeUndefined();
        expect(mainPa?.agentName).toBeUndefined();

        dispose();
      });
    });
  });

  test("approval_resolved deduplicates error toast in full-screen child view while preserving single toast for untracked approvals", async () => {
    await withMockBrowserGlobals(() => {
      clientMod.createRoot((dispose) => {
        const toasts: { message: string; kind?: string }[] = [];
        const toast = (message: string, kind?: "ok" | "err") => toasts.push({ message, kind });

        const subagents = clientMod.createSubagents({
          send: () => {},
          isOpen: () => true,
          getSessionId: () => "parent-1",
          toast,
        });
        const tr = clientMod.createTranscript({
          send: () => {},
          isOpen: () => true,
          getSessionId: () => "sub-1",
          getHostId: () => "host-1",
          toast,
          showChoice: async () => null,
          onTurnIdle: () => {},
          onUsageContext: () => {},
        });

        const req = {
          type: "tool_approval_request" as const,
          sessionId: "sub-1",
          parentSessionId: "parent-1",
          rootSessionId: "parent-1",
          agentName: "Auth Auditor",
          source: "subagent" as const,
          callId: "call-err-1",
          tool: "bash",
          args: { command: "rm -rf /tmp/x" },
        };
        subagents.noteChildApprovalRequest(req);
        tr.noteApprovalRequest(req);
        expect(subagents.pendingChildApprovals("parent-1")).toHaveLength(1);
        expect(tr.pendingApproval()?.callId).toBe("call-err-1");

        // Exact page dispatch: subHandled suppresses duplicate error toast in transcript
        const subHandled = subagents.noteApprovalResolved("sub-1", "call-err-1", "Could not persist permission rule");
        expect(subHandled).toBe(true);
        tr.noteApprovalResolved("sub-1", "call-err-1", subHandled ? undefined : "Could not persist permission rule");
        expect(toasts).toEqual([{ message: "Could not persist permission rule", kind: "err" }]);
        expect(subagents.pendingChildApprovals("parent-1")).toHaveLength(0);
        expect(tr.pendingApproval()).toBeNull();

        // Untracked approval (hydrated only via transcript snapshot) still fires ONE toast
        toasts.length = 0;
        tr.noteApprovalRequest({
          type: "tool_approval_request",
          sessionId: "sub-1",
          callId: "call-err-2",
          tool: "write",
          args: { path: "foo.ts" },
        });
        const subHandled2 = subagents.noteApprovalResolved("sub-1", "call-err-2", "Grant failed");
        expect(subHandled2).toBe(false);
        tr.noteApprovalResolved("sub-1", "call-err-2", subHandled2 ? undefined : "Grant failed");
        expect(toasts).toEqual([{ message: "Grant failed", kind: "err" }]);
        expect(tr.pendingApproval()).toBeNull();

        // Parent-answered child approval: respondChildApproval removes it optimistically,
        // and the later daemon `approval_resolved` with `error` MUST still surface ONE toast!
        toasts.length = 0;
        const parentReq = {
          type: "tool_approval_request" as const,
          sessionId: "sub-1",
          parentSessionId: "parent-1",
          rootSessionId: "parent-1",
          agentName: "Auth Auditor",
          source: "subagent" as const,
          callId: "call-err-parent-ans",
          tool: "bash",
          args: { command: "git push" },
        };
        subagents.noteChildApprovalRequest(parentReq);
        expect(subagents.pendingChildApprovals("parent-1")).toHaveLength(1);
        subagents.respondChildApproval(subagents.pendingChildApprovals("parent-1")[0]!, "always");
        expect(subagents.pendingChildApprovals("parent-1")).toHaveLength(0);
        // Daemon responds with grant-save failure while user is on parent-1
        const subHandled3 = subagents.noteApprovalResolved(
          "sub-1",
          "call-err-parent-ans",
          "Could not save global rule",
        );
        expect(subHandled3).toBe(true);
        expect(toasts).toEqual([{ message: "Could not save global rule", kind: "err" }]);

        dispose();
      });
    });
  });
});
