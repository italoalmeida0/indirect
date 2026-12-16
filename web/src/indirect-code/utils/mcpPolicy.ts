import type { McpServerDetail } from "../types";

// Each field replaces a whole list at the daemon. Discovery may be incomplete.
export function setToolEnabled(
  policy: Pick<McpServerDetail, "enabledTools" | "disabledTools">,
  name: string,
  enabled: boolean,
) {
  const denied = new Set(policy.disabledTools);
  const allowed = policy.enabledTools;
  // An empty allowlist means unrestricted. Deny even the last allowed tool by
  // name so that a later discovery cannot accidentally enable new tools.
  if (enabled) denied.delete(name);
  else denied.add(name);
  return {
    disabledTools: [...denied],
    ...(enabled && allowed?.length && !allowed.includes(name)
      ? { enabledTools: [...allowed, name] }
      : {}),
  };
}

export function setToolsEager(
  policy: Pick<McpServerDetail, "toolPolicies">,
  names: string[],
  eager: boolean,
) {
  const updates = Object.fromEntries(
    names.map((name) => [name, { ...policy.toolPolicies?.[name], eager }]),
  );
  return { tools: { ...policy.toolPolicies, ...updates } };
}
