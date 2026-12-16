import { describe, expect, test } from "bun:test";
import { setToolEnabled, setToolsEager } from "../web/src/indirect-code/utils/mcpPolicy";

describe("MCP tool policy patches", () => {
  test("disabling the last allowed tool keeps the allowlist and undiscovered denials", () => {
    const policy = { enabledTools: ["read"], disabledTools: ["offline"] };
    expect(setToolEnabled(policy, "read", false)).toEqual({ disabledTools: ["offline", "read"] });
    expect(policy).toEqual({ enabledTools: ["read"], disabledTools: ["offline"] });
  });

  test("enabling one tool removes its denial and extends only an existing allowlist", () => {
    const disabledTools = ["read", "offline"];
    expect(setToolEnabled({ disabledTools }, "read", true)).toEqual({ disabledTools: ["offline"] });
    expect(setToolEnabled({ disabledTools, enabledTools: ["list"] }, "read", true)).toEqual({
      disabledTools: ["offline"], enabledTools: ["list", "read"],
    });
  });

  test("eagerness edits keep background settings and undiscovered tools without rewriting access", () => {
    const toolPolicies = { read: { background: "off" }, offline: { eager: true } } as const;
    expect(setToolsEager({ toolPolicies }, ["read", "list"], false)).toEqual({
      tools: { read: { eager: false, background: "off" }, list: { eager: false }, offline: { eager: true } },
    });
    expect(toolPolicies.read).toEqual({ background: "off" });
  });
});
