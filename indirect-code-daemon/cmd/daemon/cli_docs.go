package main

import (
	"embed"
	"fmt"
	"strings"
)

//go:embed cli_docs/*.md
var cliDocsFS embed.FS

type cliDocMeta struct {
	Topic   string `json:"topic"`
	Title   string `json:"title"`
	Summary string `json:"summary"`
	File    string `json:"file"`
}

type cliDocHeading struct {
	Level int    `json:"level"`
	Title string `json:"title"`
}

var cliDocCatalog = []cliDocMeta{
	{
		Topic:   "overview",
		Title:   "Indirect Code CLI Overview",
		Summary: "Multi-call binary roles, on-disk slot/root layout, global flags, exit codes, and online/offline IPC behavior.",
		File:    "cli_docs/overview.md",
	},
	{
		Topic:   "plugins",
		Title:   "Indirect Code Plugins",
		Summary: "Native plugin layout, plugin.json JSONC schema, hooks.json, rules/AGENTS.md, plugin skills, variables, and CLI workflow.",
		File:    "cli_docs/plugins.md",
	},
	{
		Topic:   "skills",
		Title:   "Indirect Code Skills",
		Summary: "ES-module .js skills, skill:<stem> composition, QuickJS sandbox limits, plain-data snapshot boundary, and export schema.",
		File:    "cli_docs/skills.md",
	},
	{
		Topic:   "mcp",
		Title:   "Indirect Code MCP Servers",
		Summary: "MCP 2025-03-26 stdio & Streamable HTTP config, SSRF/env security rules, OAuth 2.0 + PKCE UI flow, and CLI management.",
		File:    "cli_docs/mcp.md",
	},
	{
		Topic:   "sessions",
		Title:   "Indirect Code Sessions & Recovery",
		Summary: "v2 segmented session store, legacy JSONL, active-turn WAL, runner states, forensic inspection, backups, and safe repair.",
		File:    "cli_docs/sessions.md",
	},
	{
		Topic:   "config",
		Title:   "Indirect Code Configuration & Projects",
		Summary: "config.json settings schema, secret redaction, protected pairing keys, atomic offline edits, and projects.json management.",
		File:    "cli_docs/config.md",
	},
	{
		Topic:   "troubleshooting",
		Title:   "Troubleshooting Indirect Code",
		Summary: "Step-by-step triage with doctor, logs, WAL/dangling-tool recovery, skill/plugin errors, MCP OAuth, and IPC diagnostics.",
		File:    "cli_docs/troubleshooting.md",
	},
}

func lookupCLIDoc(topic string) (cliDocMeta, string, bool) {
	want := strings.ToLower(strings.TrimSpace(topic))
	for _, m := range cliDocCatalog {
		if m.Topic == want {
			raw, err := cliDocsFS.ReadFile(m.File)
			if err != nil {
				return cliDocMeta{}, "", false
			}
			return m, strings.ReplaceAll(string(raw), "\r\n", "\n"), true
		}
	}
	return cliDocMeta{}, "", false
}

func parseMarkdownOutline(content string) []cliDocHeading {
	lines := strings.Split(content, "\n")
	inFence := false
	var out []cliDocHeading
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if !strings.HasPrefix(trimmed, "#") {
			continue
		}
		level := 0
		for level < len(trimmed) && trimmed[level] == '#' {
			level++
		}
		if level == 0 || level > 6 || level >= len(trimmed) || trimmed[level] != ' ' {
			continue
		}
		title := strings.TrimSpace(trimmed[level+1:])
		if title != "" {
			out = append(out, cliDocHeading{Level: level, Title: title})
		}
	}
	return out
}

func extractMarkdownSection(content, want string) (string, string, bool) {
	q := strings.ToLower(strings.TrimSpace(want))
	if q == "" {
		return "", "", false
	}
	lines := strings.Split(content, "\n")
	inFence := false

	type match struct {
		startLine int
		level     int
		title     string
		exact     bool
	}
	var best *match

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence || !strings.HasPrefix(trimmed, "#") {
			continue
		}
		level := 0
		for level < len(trimmed) && trimmed[level] == '#' {
			level++
		}
		if level == 0 || level > 6 || level >= len(trimmed) || trimmed[level] != ' ' {
			continue
		}
		title := strings.TrimSpace(trimmed[level+1:])
		low := strings.ToLower(title)
		if low == q {
			best = &match{startLine: i, level: level, title: title, exact: true}
			break
		}
		if best == nil && strings.Contains(low, q) {
			best = &match{startLine: i, level: level, title: title, exact: false}
		}
	}
	if best == nil {
		return "", "", false
	}

	endLine := len(lines)
	inFence = false
	for i := best.startLine + 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence || !strings.HasPrefix(trimmed, "#") {
			continue
		}
		level := 0
		for level < len(trimmed) && trimmed[level] == '#' {
			level++
		}
		if level > 0 && level <= best.level && level < len(trimmed) && trimmed[level] == ' ' {
			endLine = i
			break
		}
	}
	sectionText := strings.TrimSpace(strings.Join(lines[best.startLine:endLine], "\n"))
	return best.title, sectionText, true
}

func (c *cliContext) runDocs(args []string) int {
	var (
		topic       string
		outlineOnly bool
		section     string
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-h" || a == "--help":
			c.printDocsHelp()
			return 0
		case a == "--outline":
			outlineOnly = true
		case a == "--section":
			if i+1 >= len(args) {
				return c.fail(1, "missing_argument", "--section requires a heading query", "Example: indirect-code docs skills --section 'Export Schema'")
			}
			i++
			section = args[i]
		case strings.HasPrefix(a, "--section="):
			section = strings.TrimPrefix(a, "--section=")
		case strings.HasPrefix(a, "-"):
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q for docs", a), "Run 'indirect-code docs --help'")
		default:
			if topic == "" {
				topic = a
			} else {
				return c.fail(1, "unexpected_argument", fmt.Sprintf("unexpected argument %q", a), "Usage: indirect-code docs [list|<topic>] [--outline] [--section <heading>] [--json]")
			}
		}
	}

	if topic == "" || strings.EqualFold(topic, "list") {
		type listEntry struct {
			Topic    string          `json:"topic"`
			Title    string          `json:"title"`
			Summary  string          `json:"summary"`
			Headings []cliDocHeading `json:"headings,omitempty"`
		}
		items := make([]listEntry, 0, len(cliDocCatalog))
		for _, m := range cliDocCatalog {
			var hs []cliDocHeading
			if _, content, ok := lookupCLIDoc(m.Topic); ok {
				hs = parseMarkdownOutline(content)
			}
			items = append(items, listEntry{
				Topic:    m.Topic,
				Title:    m.Title,
				Summary:  m.Summary,
				Headings: hs,
			})
		}
		if c.jsonMode {
			return c.writeJSON(map[string]any{
				"ok":     true,
				"topics": items,
			})
		}
		c.println("Embedded Indirect Code documentation topics:")
		c.println("")
		for _, it := range items {
			c.printf("  %-16s %s\n", it.Topic, it.Summary)
		}
		c.println("")
		c.println("Read a topic: indirect-code docs <topic> [--outline] [--section <heading>]")
		return 0
	}

	meta, content, ok := lookupCLIDoc(topic)
	if !ok {
		names := make([]string, 0, len(cliDocCatalog))
		for _, m := range cliDocCatalog {
			names = append(names, m.Topic)
		}
		return c.fail(1, "doc_not_found", fmt.Sprintf("unknown documentation topic %q", topic), "Available topics: "+strings.Join(names, ", "))
	}

	outline := parseMarkdownOutline(content)
	if outlineOnly {
		if c.jsonMode {
			return c.writeJSON(map[string]any{
				"ok":      true,
				"topic":   meta.Topic,
				"title":   meta.Title,
				"outline": outline,
			})
		}
		c.printf("%s (%s)\n", meta.Title, meta.Topic)
		for _, h := range outline {
			indent := strings.Repeat("  ", max(0, h.Level-1))
			c.printf("%s- %s\n", indent, h.Title)
		}
		return 0
	}

	if section != "" {
		matchedTitle, sectionText, found := extractMarkdownSection(content, section)
		if !found {
			return c.fail(1, "section_not_found", fmt.Sprintf("section %q not found in topic %q", section, meta.Topic), fmt.Sprintf("Run 'indirect-code docs %s --outline' to list available headings.", meta.Topic))
		}
		if c.jsonMode {
			return c.writeJSON(map[string]any{
				"ok":      true,
				"topic":   meta.Topic,
				"title":   meta.Title,
				"section": matchedTitle,
				"content": sectionText,
			})
		}
		c.println(sectionText)
		return 0
	}

	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":      true,
			"topic":   meta.Topic,
			"title":   meta.Title,
			"summary": meta.Summary,
			"outline": outline,
			"content": content,
		})
	}
	c.println(strings.TrimRight(content, "\n"))
	return 0
}

func (c *cliContext) printDocsHelp() {
	c.println("Usage: indirect-code docs [list|<topic>] [--outline] [--section <heading>] [--json]")
	c.println("")
	c.println("Topics:")
	for _, m := range cliDocCatalog {
		c.printf("  %-16s %s\n", m.Topic, m.Summary)
	}
}
