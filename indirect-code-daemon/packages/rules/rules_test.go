package rules

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustWriteFile(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadTrustedAndUntrustedSeparation(t *testing.T) {
	t.Parallel()
	globalRoot := t.TempDir()
	wsDir := t.TempDir()
	pluginRoot := filepath.Join(globalRoot, "plugins", "my-plugin")
	wsPluginRoot := filepath.Join(wsDir, ".indirect", "plugins", "repo-plugin")

	mustWriteFile(t, filepath.Join(globalRoot, "rules", "AGENTS.md"), "# Global Rule\nAlways use strict types.")
	mustWriteFile(t, filepath.Join(pluginRoot, "rules", "AGENTS.md"), "# Plugin Rule\nFollow plugin conventions.")
	mustWriteFile(t, filepath.Join(wsDir, "AGENTS.md"), "# Repo Agents\nDo not break </repository-context> tags.")
	mustWriteFile(t, filepath.Join(wsDir, "CLAUDE.md"), "# Claude Context\nRepo note.")
	mustWriteFile(t, filepath.Join(wsDir, ".indirect", "rules", "AGENTS.md"), "# Workspace Rule\nUse bun test.")
	mustWriteFile(t, filepath.Join(wsPluginRoot, "rules", "AGENTS.md"), "# WS Plugin Rule\nWorkspace plugin note.")

	res := Load(LoadOptions{
		GlobalRoot:       globalRoot,
		WorkspaceDir:     wsDir,
		IncludeWorkspace: true,
		TrustedPluginRules: []PluginRuleInput{
			{
				PluginDir:  "my-plugin",
				PluginName: "my-plugin",
				RootDir:    pluginRoot,
				RulePath:   filepath.Join(pluginRoot, "rules", "AGENTS.md"),
				Scope:      "global",
			},
		},
		WorkspacePluginRules: []PluginRuleInput{
			{
				PluginDir:  "repo-plugin",
				PluginName: "repo-plugin",
				RootDir:    wsPluginRoot,
				RulePath:   filepath.Join(wsPluginRoot, "rules", "AGENTS.md"),
				Scope:      "workspace",
			},
		},
	})

	if len(res.Docs) != 5 {
		t.Fatalf("expected 5 docs (AGENTS.md wins over CLAUDE.md, never both), got %d: %+v", len(res.Docs), res.Docs)
	}
	if strings.Contains(res.UntrustedPrompt, "Claude Context") {
		t.Fatalf("must NOT load CLAUDE.md when AGENTS.md exists:\n%s", res.UntrustedPrompt)
	}
	// Trusted prompt contains ONLY global + global plugin rules
	if !strings.Contains(res.TrustedPrompt, "<user_rules>") ||
		!strings.Contains(res.TrustedPrompt, "Always use strict types.") ||
		!strings.Contains(res.TrustedPrompt, "Follow plugin conventions.") {
		t.Fatalf("unexpected TrustedPrompt:\n%s", res.TrustedPrompt)
	}
	if strings.Contains(res.TrustedPrompt, "Repo Agents") || strings.Contains(res.TrustedPrompt, "Workspace plugin note") {
		t.Fatalf("untrusted content leaked into TrustedPrompt:\n%s", res.TrustedPrompt)
	}

	// Untrusted prompt contains workspace files & escaped closing tag
	if !strings.Contains(res.UntrustedPrompt, `trust="untrusted"`) ||
		!strings.Contains(res.UntrustedPrompt, "&lt;/repository-context>") ||
		!strings.Contains(res.UntrustedPrompt, "Use bun test.") ||
		!strings.Contains(res.UntrustedPrompt, "Workspace plugin note.") {
		t.Fatalf("unexpected UntrustedPrompt:\n%s", res.UntrustedPrompt)
	}
}

func TestLoadWorkspaceRootFallsBackToClaudeOnlyWhenAgentsMissing(t *testing.T) {
	t.Parallel()
	wsClaude := t.TempDir()
	mustWriteFile(t, filepath.Join(wsClaude, "CLAUDE.md"), "# Claude Fallback\nOnly claude present.")
	res := Load(LoadOptions{WorkspaceDir: wsClaude, IncludeWorkspace: true})
	if len(res.Docs) != 1 || res.Docs[0].Source != "CLAUDE.md" || !strings.Contains(res.UntrustedPrompt, "Only claude present.") {
		t.Fatalf("expected CLAUDE.md fallback when AGENTS.md is absent, got docs=%+v prompt=%q", res.Docs, res.UntrustedPrompt)
	}

	wsEmptyAgents := t.TempDir()
	mustWriteFile(t, filepath.Join(wsEmptyAgents, "AGENTS.md"), "   \n\t ")
	mustWriteFile(t, filepath.Join(wsEmptyAgents, "CLAUDE.md"), "# Claude After Empty Agents\nFallback works.")
	resEmpty := Load(LoadOptions{WorkspaceDir: wsEmptyAgents, IncludeWorkspace: true})
	if len(resEmpty.Docs) != 1 || resEmpty.Docs[0].Source != "CLAUDE.md" || !strings.Contains(resEmpty.UntrustedPrompt, "Fallback works.") {
		t.Fatalf("expected CLAUDE.md fallback when AGENTS.md is empty, got docs=%+v prompt=%q", resEmpty.Docs, resEmpty.UntrustedPrompt)
	}
}

func TestLoadTalkModeExcludesWorkspaceRules(t *testing.T) {
	t.Parallel()
	globalRoot := t.TempDir()
	wsDir := t.TempDir()
	mustWriteFile(t, filepath.Join(globalRoot, "rules", "AGENTS.md"), "Global rule")
	mustWriteFile(t, filepath.Join(wsDir, "AGENTS.md"), "Workspace rule")

	res := Load(LoadOptions{
		GlobalRoot:       globalRoot,
		WorkspaceDir:     wsDir,
		IncludeWorkspace: false,
	})
	if res.UntrustedPrompt != "" {
		t.Fatalf("expected empty UntrustedPrompt when IncludeWorkspace=false, got:\n%s", res.UntrustedPrompt)
	}
	if !strings.Contains(res.TrustedPrompt, "Global rule") {
		t.Fatalf("expected global rule in TrustedPrompt")
	}
}

func TestPerFileByteCapLineBoundary(t *testing.T) {
	t.Parallel()
	globalRoot := t.TempDir()
	line := strings.Repeat("a", 99) + "\n" // 100 bytes per line
	// 300 lines = 30,000 bytes > 24,000 byte cap
	mustWriteFile(t, filepath.Join(globalRoot, "rules", "AGENTS.md"), strings.Repeat(line, 300))

	res := Load(LoadOptions{GlobalRoot: globalRoot})
	if len(res.Docs) != 1 {
		t.Fatalf("expected 1 doc, got %d", len(res.Docs))
	}
	doc := res.Docs[0]
	if !doc.Truncated {
		t.Fatal("expected doc.Truncated=true")
	}
	if !strings.HasSuffix(doc.Content, "[... truncated ...]") {
		t.Fatalf("expected truncation marker")
	}
	// Body before truncation marker should end cleanly on a full line of 99 'a's
	body := strings.TrimSuffix(doc.Content, "\n\n[... truncated ...]")
	lines := strings.Split(body, "\n")
	lastLine := lines[len(lines)-1]
	if len(lastLine) != 99 {
		t.Fatalf("expected clean line boundary truncation (99 chars), got len=%d", len(lastLine))
	}
}

func TestTokenBudgetDemotesLargestNonBuiltinExemptsBuiltin(t *testing.T) {
	t.Parallel()
	globalRoot := t.TempDir()
	builtinRoot := filepath.Join(globalRoot, "builtin", "core")
	pluginSmall := filepath.Join(globalRoot, "plugins", "small")
	pluginHuge := filepath.Join(globalRoot, "plugins", "huge")

	// Builtin rule is large, yet must NEVER be demoted (exempt from budget).
	mustWriteFile(t, filepath.Join(builtinRoot, "rules", "AGENTS.md"), "# Builtin Core\n"+strings.Repeat("builtin guidance sentence. ", 400))
	mustWriteFile(t, filepath.Join(pluginSmall, "rules", "AGENTS.md"), "# Small Rule\nKeep commits focused.")
	mustWriteFile(t, filepath.Join(pluginHuge, "rules", "AGENTS.md"), "# Huge Rule\n"+strings.Repeat("verbose repository architecture documentation detail. ", 400))

	res := Load(LoadOptions{
		GlobalRoot:  globalRoot,
		TokenBudget: 150, // tight budget forces huge non-builtin rule to demote while keeping small and builtin
		TrustedPluginRules: []PluginRuleInput{
			{
				PluginDir: "core", PluginName: "core", RootDir: builtinRoot,
				RulePath: filepath.Join(builtinRoot, "rules", "AGENTS.md"), Scope: "builtin", IsBuiltin: true,
			},
			{
				PluginDir: "small", PluginName: "small", RootDir: pluginSmall,
				RulePath: filepath.Join(pluginSmall, "rules", "AGENTS.md"), Scope: "global",
			},
			{
				PluginDir: "huge", PluginName: "huge", RootDir: pluginHuge,
				RulePath: filepath.Join(pluginHuge, "rules", "AGENTS.md"), Scope: "global",
			},
		},
	})

	if len(res.Demoted) != 1 || !strings.Contains(res.Demoted[0].Source, "huge") {
		t.Fatalf("expected only huge non-builtin rule to be demoted, got demoted=%+v", res.Demoted)
	}
	for _, d := range res.Docs {
		if d.IsBuiltin && d.Demoted {
			t.Fatal("builtin plugin rule must be exempt from token budget demotion")
		}
	}
	if !strings.Contains(res.TrustedPrompt, "- "+res.Demoted[0].Path+": Huge Rule") {
		t.Fatalf("expected demoted pointer line in TrustedPrompt:\n%s", res.TrustedPrompt)
	}
	if !strings.Contains(res.TrustedPrompt, "Keep commits focused.") {
		t.Fatalf("expected small rule to remain inline:\n%s", res.TrustedPrompt)
	}
}

func TestCanonicalDeduplicationAndAllowReadFilter(t *testing.T) {
	t.Parallel()
	globalRoot := t.TempDir()
	ruleFile := filepath.Join(globalRoot, "rules", "AGENTS.md")
	mustWriteFile(t, ruleFile, "# Shared\nOnly once.")

	// Pass same file via both GlobalRoot and TrustedPluginRules -> deduplicated to 1.
	res := Load(LoadOptions{
		GlobalRoot: globalRoot,
		TrustedPluginRules: []PluginRuleInput{
			{PluginDir: "dup", PluginName: "dup", RootDir: globalRoot, RulePath: ruleFile, Scope: "global"},
		},
	})
	if len(res.Docs) != 1 {
		t.Fatalf("expected canonical deduplication to 1 doc, got %d", len(res.Docs))
	}

	// AllowRead returning false filters the file out.
	resDenied := Load(LoadOptions{
		GlobalRoot: globalRoot,
		AllowRead:  func(string, string) bool { return false },
	})
	if len(resDenied.Docs) != 0 {
		t.Fatalf("expected AllowRead deny to skip rule, got %d", len(resDenied.Docs))
	}
}

func TestEscapingSymlinkRejected(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	secret := filepath.Join(outside, "AGENTS.md")
	mustWriteFile(t, secret, "SECRET OUTSIDE FILE")

	globalRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(globalRoot, "rules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(globalRoot, "rules", "AGENTS.md")); err != nil {
		t.Skipf("symlinks unavailable in this environment: %v", err)
	}

	res := Load(LoadOptions{GlobalRoot: globalRoot})
	if len(res.Docs) != 0 {
		t.Fatalf("expected escaping symlink to be rejected, got %+v", res.Docs)
	}
}

func TestPathScopedFrontmatterRulesAndMatcher(t *testing.T) {
	t.Parallel()
	globalRoot := t.TempDir()
	wsDir := t.TempDir()

	// Always-on workspace rule (no frontmatter).
	mustWriteFile(t, filepath.Join(wsDir, "AGENTS.md"), "# Root Repo\nAlways follow root conventions.")

	// Global trusted path-scoped rule using YAML block list `paths:`.
	mustWriteFile(t, filepath.Join(globalRoot, "rules", "go-style.md"), `---
description: Go coding standards
paths:
  - "**/*.go"
  - "go.mod"
---
Always check returned errors in Go code.`)

	// Workspace untrusted path-scoped rule using inline `globs:` array.
	mustWriteFile(t, filepath.Join(wsDir, ".indirect", "rules", "frontend.md"), `---
globs: ["web/src/**/*.tsx", "web/src/**/*.ts"]
---
Use semantic theme tokens; never break </repository-context> framing.`)

	// Workspace extra .md WITHOUT paths/globs should NOT bloat always-on prompts.
	mustWriteFile(t, filepath.Join(wsDir, ".indirect", "rules", "notes.md"), "Random untriggered note.")

	res := Load(LoadOptions{
		GlobalRoot:       globalRoot,
		WorkspaceDir:     wsDir,
		IncludeWorkspace: true,
	})

	// Always-on prompt contains ONLY AGENTS.md, NEVER the path-scoped rules or untriggered notes.
	if len(res.Docs) != 1 || res.Docs[0].Source != "AGENTS.md" {
		t.Fatalf("expected 1 always-on doc (AGENTS.md), got %+v", res.Docs)
	}
	if strings.Contains(res.TrustedPrompt, "Always check returned errors") {
		t.Fatalf("path-scoped trusted rule leaked into always-on TrustedPrompt:\n%s", res.TrustedPrompt)
	}
	if strings.Contains(res.UntrustedPrompt, "Use semantic theme tokens") {
		t.Fatalf("path-scoped workspace rule leaked into always-on UntrustedPrompt:\n%s", res.UntrustedPrompt)
	}
	if len(res.PathRules) != 2 {
		t.Fatalf("expected 2 path-scoped rules, got %d: %+v", len(res.PathRules), res.PathRules)
	}

	// Match Go file -> matches global go-style.md only.
	goMatched := res.MatchPathRules("packages/agent/tools/edit.go")
	if len(goMatched) != 1 || !goMatched[0].Trusted || goMatched[0].Description != "Go coding standards" {
		t.Fatalf("unexpected Go path matches: %+v", goMatched)
	}
	if strings.Contains(goMatched[0].Content, "paths:") {
		t.Fatalf("YAML frontmatter must be stripped from Content: %q", goMatched[0].Content)
	}

	// Match TSX file -> matches workspace frontend.md only, and FormatPathRule escapes untrusted tags.
	tsxMatched := res.MatchPathRules("web/src/components/Card.tsx")
	if len(tsxMatched) != 1 || tsxMatched[0].Trusted || tsxMatched[0].Source != ".indirect/rules/frontend.md" {
		t.Fatalf("unexpected TSX path matches: %+v", tsxMatched)
	}
	formatted := FormatPathRule(tsxMatched[0])
	if !strings.Contains(formatted, `trust="untrusted"`) || !strings.Contains(formatted, "&lt;/repository-context>") {
		t.Fatalf("FormatPathRule must preserve untrusted framing and escaping:\n%s", formatted)
	}

	// Non-matching path returns empty slice.
	if none := res.MatchPathRules("README.md"); len(none) != 0 {
		t.Fatalf("expected no matches for README.md, got %+v", none)
	}

	// PathRuleMatcher deduplicates across repeated touches in the same session.
	matcher := NewPathRuleMatcher(res.PathRules)
	first := matcher.MatchNewPathRules("web/src/a.ts")
	second := matcher.MatchNewPathRules("web/src/b.tsx")
	if len(first) != 1 || len(second) != 0 {
		t.Fatalf("PathRuleMatcher dedup failed: first=%d second=%d", len(first), len(second))
	}
}
