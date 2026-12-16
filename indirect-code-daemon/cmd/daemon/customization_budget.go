package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/rules"
	"indirect/indirect-code-daemon/packages/skills"
)

const DefaultCustomizationTokenBudget = 20_000

// CustomizationBudgetInput feeds the single shared 20,000-token customization
// budget across Eager MCP tool schemas, the <mcp_servers> prompt block, and
// non-builtin skill descriptions.
type CustomizationBudgetInput struct {
	Servers     []*mcpServerSnapshot
	Skills      []skills.Skill
	Mode        string
	HasReadTool bool
	TokenBudget int
}

// CustomizationBudgetOutput is the deterministic, prompt-cache-stable result
// of ComputeCustomizationBudget.
type CustomizationBudgetOutput struct {
	EagerTools         []tools.EagerMCPToolSpec
	MCPPromptSection   string
	SkillListing       string
	TotalTokens        int
	DemotedEager       []string
	DemotedLazyServers []string
	DemotedSkills      []string
}

type budgetEagerEntry struct {
	serverIdx int
	toolIdx   int
	spec      tools.EagerMCPToolSpec
	tokens    int
	demoted   bool
}

type budgetServerState struct {
	snap          *mcpServerSnapshot
	indexOnly     bool
	lazyToolNames []string // enabled non-AppOnly tools that are currently lazy
	eagerCount    int
}

type budgetSkillEntry struct {
	skill      skills.Skill
	isBuiltin  bool
	nameOnly   bool
	fullTokens int
	minTokens  int
}

// ComputeCustomizationBudget enforces the shared 20,000-token ceiling across
// Eager MCP schemas, <mcp_servers> lazy tool lists, and non-builtin skill
// descriptions using btdby4 token counting (rules.CountTokens).
//
// Deterministic eviction order:
//  1. Largest Eager MCP tool schemas -> demote to Lazy
//  2. Largest Lazy MCP server tool lists -> demote to index.json pointer
//  3. Largest non-builtin skill descriptions -> demote to name-only
func ComputeCustomizationBudget(in CustomizationBudgetInput) CustomizationBudgetOutput {
	budget := in.TokenBudget
	if budget <= 0 {
		budget = DefaultCustomizationTokenBudget
	}

	// Sort servers deterministically.
	servers := make([]*mcpServerSnapshot, 0, len(in.Servers))
	for _, s := range in.Servers {
		if s != nil {
			servers = append(servers, s)
		}
	}
	sort.Slice(servers, func(i, j int) bool {
		if servers[i].Spec.Name != servers[j].Spec.Name {
			return servers[i].Spec.Name < servers[j].Spec.Name
		}
		return servers[i].Spec.ID < servers[j].Spec.ID
	})

	// Sort skills deterministically.
	skillList := make([]skills.Skill, len(in.Skills))
	copy(skillList, in.Skills)
	sort.Slice(skillList, func(i, j int) bool { return skillList[i].Name < skillList[j].Name })

	builtins, _ := builtinSkills()

	// Globally disambiguate colliding eager wire names across ALL active servers
	// using the exact same algorithm as ResolveEagerWireTool.
	wireByTool, _ := buildGlobalEagerWireBindings(servers)

	// Build initial eager list and server states.
	srvStates := make([]*budgetServerState, len(servers))
	var eagerEntries []*budgetEagerEntry

	for si, srv := range servers {
		st := &budgetServerState{snap: srv}
		srvStates[si] = st
		for ti, rt := range srv.Tools {
			if !rt.Enabled || rt.Tool.AppOnly {
				continue
			}
			if rt.Eager {
				wireName := wireByTool[srv.Spec.ID+"\x00"+rt.Tool.Name]
				if wireName == "" {
					wireName = rt.WireName
				}
				spec := tools.EagerMCPToolSpec{
					WireName:       wireName,
					ServerID:       srv.Spec.ID,
					ServerName:     srv.Spec.Name,
					RemoteToolName: rt.Tool.Name,
					Description:    rt.Tool.Description,
					InputSchema:    rt.Tool.InputSchema,
					UIResourceURI:  rt.Tool.UIResourceURI,
					BackgroundMode: rt.Background,
				}
				eagerEntries = append(eagerEntries, &budgetEagerEntry{
					serverIdx: si,
					toolIdx:   ti,
					spec:      spec,
					tokens:    estimateEagerToolTokens(spec),
				})
				st.eagerCount++
			}
		}
	}

	skillEntries := make([]*budgetSkillEntry, len(skillList))
	for i, sk := range skillList {
		_, isBuiltin := builtins[sk.Name]
		if sk.Scope == "builtin" {
			isBuiltin = true
		}
		fullLine := fmt.Sprintf("- %s: %s\n", sk.Name, sk.Description)
		minLine := fmt.Sprintf("- %s\n", sk.Name)
		skillEntries[i] = &budgetSkillEntry{
			skill:      sk,
			isBuiltin:  isBuiltin,
			fullTokens: rules.CountTokens(fullLine),
			minTokens:  rules.CountTokens(minLine),
		}
	}

	// Helper: rebuild per-server lazy lists based on current demoted flags.
	rebuildLazyLists := func() {
		demotedSet := make(map[string]bool)
		for _, e := range eagerEntries {
			if e.demoted {
				demotedSet[e.spec.ServerID+"\x00"+e.spec.RemoteToolName] = true
			}
		}
		for _, st := range srvStates {
			st.lazyToolNames = st.lazyToolNames[:0]
			st.eagerCount = 0
			for _, rt := range st.snap.Tools {
				if !rt.Enabled || rt.Tool.AppOnly {
					continue
				}
				isEager := rt.Eager && !demotedSet[st.snap.Spec.ID+"\x00"+rt.Tool.Name]
				if isEager {
					st.eagerCount++
				} else {
					st.lazyToolNames = append(st.lazyToolNames, rt.Tool.Name)
				}
			}
		}
	}

	renderAll := func() (mcpPrompt string, skillListing string, total int) {
		rebuildLazyLists()
		mcpPrompt = renderMCPServersPrompt(srvStates, in.HasReadTool)
		skillListing = renderSkillListing(skillEntries)
		total = rules.CountTokens(mcpPrompt) + rules.CountTokens(skillListing)
		for _, e := range eagerEntries {
			if !e.demoted {
				total += e.tokens
			}
		}
		return mcpPrompt, skillListing, total
	}

	var demotedEager []string
	var demotedLazyServers []string
	var demotedSkills []string

	mcpPrompt, skillListing, total := renderAll()

	// Phase 1: Evict largest Eager MCP tool schemas -> Lazy.
	for total > budget {
		bestIdx := -1
		for i, e := range eagerEntries {
			if e.demoted {
				continue
			}
			if bestIdx < 0 || e.tokens > eagerEntries[bestIdx].tokens ||
				(e.tokens == eagerEntries[bestIdx].tokens && e.spec.WireName < eagerEntries[bestIdx].spec.WireName) {
				bestIdx = i
			}
		}
		if bestIdx < 0 {
			break
		}
		eagerEntries[bestIdx].demoted = true
		demotedEager = append(demotedEager, eagerEntries[bestIdx].spec.WireName)
		mcpPrompt, skillListing, total = renderAll()
	}

	// Phase 2: Evict largest Lazy MCP server tool lists -> index.json pointer.
	for total > budget {
		bestIdx := -1
		bestCost := -1
		for i, st := range srvStates {
			if st.indexOnly || len(st.lazyToolNames) == 0 {
				continue
			}
			cost := rules.CountTokens(renderSingleMCPServerSection(st, in.HasReadTool))
			if bestIdx < 0 || cost > bestCost || (cost == bestCost && st.snap.Spec.Name < srvStates[bestIdx].snap.Spec.Name) {
				bestIdx = i
				bestCost = cost
			}
		}
		if bestIdx < 0 {
			break
		}
		srvStates[bestIdx].indexOnly = true
		demotedLazyServers = append(demotedLazyServers, srvStates[bestIdx].snap.Spec.Name)
		mcpPrompt, skillListing, total = renderAll()
	}

	// Phase 3: Evict largest non-builtin skill descriptions -> name-only.
	for total > budget {
		bestIdx := -1
		bestSavings := 0
		for i, se := range skillEntries {
			if se.isBuiltin || se.nameOnly {
				continue
			}
			savings := se.fullTokens - se.minTokens
			if savings <= 0 {
				continue
			}
			if bestIdx < 0 || savings > bestSavings || (savings == bestSavings && se.skill.Name < skillEntries[bestIdx].skill.Name) {
				bestIdx = i
				bestSavings = savings
			}
		}
		if bestIdx < 0 {
			break
		}
		skillEntries[bestIdx].nameOnly = true
		demotedSkills = append(demotedSkills, skillEntries[bestIdx].skill.Name)
		mcpPrompt, skillListing, total = renderAll()
	}

	var keptEager []tools.EagerMCPToolSpec
	for _, e := range eagerEntries {
		if !e.demoted {
			keptEager = append(keptEager, e.spec)
		}
	}
	sort.Slice(keptEager, func(i, j int) bool { return keptEager[i].WireName < keptEager[j].WireName })

	return CustomizationBudgetOutput{
		EagerTools:         keptEager,
		MCPPromptSection:   mcpPrompt,
		SkillListing:       skillListing,
		TotalTokens:        total,
		DemotedEager:       demotedEager,
		DemotedLazyServers: demotedLazyServers,
		DemotedSkills:      demotedSkills,
	}
}

func estimateEagerToolTokens(spec tools.EagerMCPToolSpec) int {
	raw, _ := json.Marshal(struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Schema      json.RawMessage `json:"schema"`
	}{
		Name:        spec.WireName,
		Description: spec.Description,
		Schema:      spec.InputSchema,
	})
	return rules.CountTokens(string(raw))
}

func renderMCPServersPrompt(servers []*budgetServerState, hasReadTool bool) string {
	if len(servers) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n<mcp_servers>\n")
	if hasReadTool {
		b.WriteString("Connected MCP servers are available. Eager tools (prefixed `mcp_`) can be called directly. For lazy tools, read the tool's schema JSON file under the server's schema directory (or `index.json`) using `read`, then invoke `call_mcp_tool({ server_name, tool_name, arguments })`.\n")
	} else {
		b.WriteString("Connected MCP servers are available. Eager tools (prefixed `mcp_`) can be called directly. For lazy tools, inspect the tool's parameters with `mcp_tool_schema({ server_name, tool_name })`, then invoke `call_mcp_tool({ server_name, tool_name, arguments })`.\n")
	}
	for _, st := range servers {
		b.WriteString(renderSingleMCPServerSection(st, hasReadTool))
	}
	b.WriteString("</mcp_servers>\n")
	return b.String()
}

func renderSingleMCPServerSection(st *budgetServerState, hasReadTool bool) string {
	srv := st.snap
	var b strings.Builder
	fmt.Fprintf(&b, "\n## MCP Server: %s\n", srv.Spec.Name)
	if hasReadTool && srv.MaterializedDir != "" {
		fmt.Fprintf(&b, "Schema directory (read-only): %s\n", srv.MaterializedDir)
		if srv.HasInstructions {
			fmt.Fprintf(&b, "Instructions file: %s\n", filepath.Join(srv.MaterializedDir, "instructions.md"))
		}
	} else if srv.HasInstructions {
		inst := strings.TrimSpace(srv.Instructions)
		if runes := []rune(inst); len(runes) > 1000 {
			inst = string(runes[:1000]) + "…"
		}
		fmt.Fprintf(&b, "Instructions: %s\n", inst)
	}
	if srv.HasResourcesCap {
		fmt.Fprintf(&b, "Resources: supported (%d listed; use list_resources / read_resource)\n", srv.ResourceCount)
	}
	if len(st.lazyToolNames) > 0 {
		if st.indexOnly {
			if hasReadTool && srv.MaterializedDir != "" {
				fmt.Fprintf(&b, "Lazy tools (%d): read %s to discover tool names and schema files.\n",
					len(st.lazyToolNames), filepath.Join(srv.MaterializedDir, "index.json"))
			} else {
				fmt.Fprintf(&b, "Lazy tools (%d): tool list collapsed for token budget; call `mcp_tool_schema({ server_name: %q, tool_name })` to inspect a tool.\n",
					len(st.lazyToolNames), srv.Spec.Name)
			}
		} else {
			if hasReadTool && srv.MaterializedDir != "" {
				b.WriteString("Lazy tools (read `<schema_dir>/<file>` then call `call_mcp_tool`):\n")
				for _, tname := range st.lazyToolNames {
					rt := srv.ToolsByName[tname]
					if rt.MaterializedFile != "" {
						fmt.Fprintf(&b, "- %s (%s)\n", tname, rt.MaterializedFile)
					} else {
						fmt.Fprintf(&b, "- %s\n", tname)
					}
				}
			} else {
				fmt.Fprintf(&b, "Lazy tools (inspect with `mcp_tool_schema` then call `call_mcp_tool`): %s\n",
					strings.Join(st.lazyToolNames, ", "))
			}
		}
	}
	return b.String()
}

func renderSkillListing(entries []*budgetSkillEntry) string {
	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Skills available (name exactly as listed):\n")
	for _, se := range entries {
		if se.nameOnly || strings.TrimSpace(se.skill.Description) == "" {
			fmt.Fprintf(&b, "- %s\n", se.skill.Name)
		} else {
			fmt.Fprintf(&b, "- %s: %s\n", se.skill.Name, se.skill.Description)
		}
	}
	return b.String()
}
