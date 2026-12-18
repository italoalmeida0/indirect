package skills

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadPluginSkillsSiblingAndBuiltinImports(t *testing.T) {
	t.Parallel()
	skillsDir := t.TempDir()

	// Sibling base-only helper module
	if err := os.WriteFile(filepath.Join(skillsDir, "_shared.js"), []byte(`
		export default {
			name: "_shared",
			description: "shared helper",
			usable: "never",
			body: "Shared body.",
		};
	`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Main plugin skill importing both a builtin and sibling module
	if err := os.WriteFile(filepath.Join(skillsDir, "review.js"), []byte(`
		import base from "skill:agentic_base";
		import shared from "skill:_shared";
		export default {
			...base,
			name: "review",
			description: "Plugin PR review skill",
			usable: "ask",
			disableSlashCommand: true,
			disableModelInvocation: true,
			permissions: { ...base.permissions, edit: "deny" },
			body: base.body + "\n" + shared.body + "\nReview PRs carefully.",
		};
	`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Non-.js file must be ignored completely
	if err := os.WriteFile(filepath.Join(skillsDir, "README.md"), []byte(`# ignored`), 0o644); err != nil {
		t.Fatal(err)
	}

	builtins := []Source{{
		Path: "agentic_base.js",
		Data: []byte(`
			export default {
				name: "agentic_base",
				description: "builtin base",
				usable: "never",
				permissions: { read: "yolo", edit: "ask", mcp: "ask" },
				body: "Base body.",
			};
		`),
	}}

	loaded, errs := LoadPluginSkills("gh-dir", "github-tools", "GitHub Tools", "global", skillsDir, builtins)
	if len(errs) != 0 {
		t.Fatalf("unexpected load errors: %+v", errs)
	}
	sk, ok := loaded["github-tools:review"]
	if !ok {
		t.Fatalf("expected skill keyed as github-tools:review, got keys: %+v", loaded)
	}
	if sk.Name != "github-tools:review" ||
		sk.PluginDir != "gh-dir" ||
		sk.PluginName != "github-tools" ||
		sk.PluginDisplayName != "GitHub Tools" ||
		sk.Scope != "global" {
		t.Fatalf("unexpected provenance metadata: %+v", sk)
	}
	if !sk.DisableSlashCommand || !sk.DisableModelInvocation {
		t.Fatalf("expected disableSlashCommand and disableModelInvocation true, got %+v", sk)
	}
	if sk.Body != "Base body.\nShared body.\nReview PRs carefully." {
		t.Fatalf("unexpected composed body: %q", sk.Body)
	}
	if sk.Permissions["edit"].Policy != PolicyDeny || sk.Permissions["mcp"].Policy != PolicyAsk {
		t.Fatalf("unexpected permissions: %+v", sk.Permissions)
	}

	// Verify Resolve hides disableModelInvocation from Listed while still allowing direct activation
	eff, err := Resolve(loaded, map[string]SessionSkill{
		"github-tools:review": {Priority: 1, Active: true},
	}, "agentic")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if eff.Listed["github-tools:review"] {
		t.Fatal("disableModelInvocation skill must not be listed for autonomous use_skill")
	}
	if len(eff.Order) != 1 || eff.Order[0] != "github-tools:review" {
		t.Fatalf("user-activated disableModelInvocation skill should still be active in Order: %+v", eff.Order)
	}
}

func TestDisableFlagsMustBeBoolean(t *testing.T) {
	t.Parallel()
	_, err := Parse("bad.js", []byte(`
		export default {
			name: "bad",
			description: "bad",
			disableModelInvocation: "yes",
			body: "x",
		};
	`))
	if err == nil {
		t.Fatal("expected error for non-boolean disableModelInvocation")
	}
}

func TestEffectiveToolDecisionMCPCategory(t *testing.T) {
	t.Parallel()
	store := map[string]Skill{
		"base": {
			Name:        "base",
			Description: "base",
			Permissions: map[string]PermSpec{
				"read":            {Policy: PolicyYolo},
				"mcp":             {Policy: PolicyAsk},
				"mcp_tool_schema": {Policy: PolicyYolo},
			},
		},
		"deny_call": {
			Name:        "deny_call",
			Description: "deny call_mcp_tool only",
			Permissions: map[string]PermSpec{
				"call_mcp_tool": {Policy: PolicyDeny},
			},
		},
		"deny_all_mcp": {
			Name:        "deny_all_mcp",
			Description: "deny all mcp",
			Permissions: map[string]PermSpec{
				"mcp": {Policy: PolicyDeny},
			},
		},
	}

	// Base skill alone: exact mcp_tool_schema wins over mcp category; other MCP tools use mcp category.
	eff1, err := Resolve(store, map[string]SessionSkill{
		"base": {Priority: 1, Active: true},
	}, "agentic")
	if err != nil {
		t.Fatal(err)
	}
	if got := eff1.ToolDecision("mcp_tool_schema"); got != PolicyYolo {
		t.Fatalf("mcp_tool_schema = %q, want yolo", got)
	}
	for _, tool := range []string{"call_mcp_tool", "list_resources", "read_resource", "mcp_github_list_issues"} {
		if got := eff1.ToolDecision(tool); got != PolicyAsk {
			t.Fatalf("ToolDecision(%q) = %q, want ask", tool, got)
		}
	}
	if got := eff1.ToolDecision("bash"); got != PolicyDeny {
		t.Fatalf("non-MCP tool bash = %q, want deny", got)
	}

	// Higher-priority skill denying call_mcp_tool overrides base's mcp:ask while leaving other MCP tools at ask.
	eff2, err := Resolve(store, map[string]SessionSkill{
		"base":      {Priority: 1, Active: true},
		"deny_call": {Priority: 2, Active: true},
	}, "agentic")
	if err != nil {
		t.Fatal(err)
	}
	if got := eff2.ToolDecision("call_mcp_tool"); got != PolicyDeny {
		t.Fatalf("call_mcp_tool = %q, want deny", got)
	}
	if got := eff2.ToolDecision("list_resources"); got != PolicyAsk {
		t.Fatalf("list_resources = %q, want ask", got)
	}

	// Higher-priority skill denying entire mcp category overrides base's exact mcp_tool_schema:yolo.
	eff3, err := Resolve(store, map[string]SessionSkill{
		"base":         {Priority: 1, Active: true},
		"deny_all_mcp": {Priority: 2, Active: true},
	}, "agentic")
	if err != nil {
		t.Fatal(err)
	}
	if got := eff3.ToolDecision("mcp_tool_schema"); got != PolicyDeny {
		t.Fatalf("mcp_tool_schema with higher-scope mcp:deny = %q, want deny", got)
	}
	if got := eff3.ToolDecision("mcp_github_search"); got != PolicyDeny {
		t.Fatalf("mcp_github_search with higher-scope mcp:deny = %q, want deny", got)
	}
}
