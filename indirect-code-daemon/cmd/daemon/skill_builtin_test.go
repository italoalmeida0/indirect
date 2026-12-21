package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/skills"
)

// Builtin skills live ONLY in the binary: builtin_skills/*.js is embedded
// and parsed from RAM, never written to the machine's skills directory.
func TestBuiltinSkillsParseFromBinary(t *testing.T) {
	t.Parallel()
	entries, err := fs.ReadDir(builtinSkillsFS, "builtin_skills")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 33 {
		t.Fatalf("embedded builtin files = %d, want 33", len(entries))
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".js") {
			t.Fatalf("builtin skill file %q is not a JavaScript module", e.Name())
		}
	}

	list, errs := builtinSkills()
	if len(errs) > 0 {
		t.Fatalf("builtin parse errors: %v", errs)
	}
	if len(list) != 33 {
		t.Fatalf("parsed builtins = %d, want 33: %v", len(list), list)
	}
	for _, name := range []string{
		"agentic_base", "talk_base", "talk", "build", "plan", "learning", "swarm",
		"harness_assistant", "app_builder",
		"mnemonist", "graphology", "talisman", "obliterator", "pandemonium",
		"generative_ui", "generative_ui_agentic", "generative_ui_talk",
		"genui_games", "genui_visualizers", "genui_dashboards", "genui_engineering",
		"genui_ai_apps", "genui_forms", "genui_science", "genui_spatial",
		"genui_business", "genui_education", "genui_creative",
		"subagents", "subagent_general", "subagent_explore",
		"swarm_worker", "swarm_monitor",
	} {
		if _, ok := list[name]; !ok {
			t.Fatalf("builtin %q missing from the embedded set", name)
		}
	}

	// Composition happens in JavaScript: each mode imports its base, spreads
	// it and appends its own body, so the loaded skill carries the complete
	// result — there is no dependency list left for Go to walk.
	for name, sk := range list {
		if strings.Contains(fmt.Sprint(sk.Permissions), "inherit") {
			t.Fatalf("%s still carries an unresolved inherit policy: %+v", name, sk.Permissions)
		}
	}
	agentic := list["agentic_base"]
	if agentic.Usable != "never" || agentic.Mode != "agentic" || len(agentic.Permissions) != 19 || agentic.Base || agentic.Icon != "" || agentic.Order != 0 || agentic.DisplayName != "" {
		t.Fatalf("agentic_base conversion drifted: %+v", agentic)
	}
	if agentic.Permissions["read"].Policy != skills.PolicyAsk || agentic.Permissions["inspect_images"].Policy != skills.PolicyAsk || agentic.Permissions["session_history"].Policy != skills.PolicyYolo || agentic.Permissions["explore"].Policy != skills.PolicyAsk || agentic.Permissions["mcp"].Policy != skills.PolicyAsk {
		t.Fatalf("agentic_base must keep the base grants: %+v", agentic.Permissions)
	}
	talkBase := list["talk_base"]
	if talkBase.Usable != "never" || talkBase.Mode != "talk" || talkBase.Base || talkBase.Icon != "" || talkBase.Order != 0 || talkBase.DisplayName != "" {
		t.Fatalf("talk_base mixin drifted: %+v", talkBase)
	}
	talk := list["talk"]
	if !talk.Base || talk.Order != 40 || talk.Icon != "iconoven:messages" || talk.DisplayName != "" || talk.SilentNotify || talk.Mode != "talk" || talk.ApprovalMode != "yolo" || talk.Usable != "deny" || talk.Permissions["web_search"].Policy != skills.PolicyYolo || talk.Permissions["session_history"].Policy != skills.PolicyYolo || talk.Permissions["mcp"].Policy != skills.PolicyAsk || !strings.HasPrefix(talk.Body, "You are a helpful AI assistant.") || !strings.Contains(talk.Body, "fast conversational chat") || !strings.Contains(talk.Body, "Fast, high-craft iterative workflow") {
		t.Fatalf("talk conversion drifted: %+v", talk)
	}
	if talk.Permissions["widget_set"].Policy != skills.PolicyYolo || talk.Permissions["widget_set"].Args["src_file"] != skills.PolicyDeny {
		t.Fatalf("talk widget_set must keep the concrete policy plus the denied argument: %+v", talk.Permissions["widget_set"])
	}
	if !containsStr(talk.Provides, "generative_ui_talk") || !containsStr(talk.Provides, "generative_ui") {
		t.Fatalf("talk must spread generative_ui_talk provides: %+v", talk.Provides)
	}
	build := list["build"]
	if !build.Base || build.Order != 10 || build.Icon != "iconoven:hammer" || build.DisplayName != "" || build.SilentNotify || build.Mode != "agentic" || build.Usable != "deny" || build.Permissions["read"].Policy != skills.PolicyAsk {
		t.Fatalf("build conversion drifted: %+v", build)
	}
	plan := list["plan"]
	if !plan.Base || plan.Order != 20 || plan.Icon != "iconoven:list-checks" || plan.DisplayName != "" || plan.SilentNotify {
		t.Fatalf("plan base metadata drifted: %+v", plan)
	}
	learning := list["learning"]
	if !learning.Base || learning.Order != 30 || learning.Icon != "iconoven:graduation-cap" || learning.DisplayName != "" || !learning.SilentNotify {
		t.Fatalf("learning base metadata drifted: %+v", learning)
	}
	harnessAssist := list["harness_assistant"]
	if harnessAssist.Base || harnessAssist.Order != 90 || harnessAssist.Icon != "iconoven:wrench" || harnessAssist.DisplayName != "Harness Assistant" || harnessAssist.Usable != "never" || harnessAssist.Mode != "agentic" || !strings.Contains(harnessAssist.Body, "INDIRECT_BIN") {
		t.Fatalf("harness_assistant builtin metadata drifted: %+v", harnessAssist)
	}
	appBuilder := list["app_builder"]
	if appBuilder.Base || appBuilder.Order != 95 || appBuilder.Icon != "iconoven:layers" || appBuilder.DisplayName != "App Builder" || appBuilder.Usable != "never" || appBuilder.Mode != "agentic" || appBuilder.Permissions["app_deploy"].Policy != skills.PolicyYolo || appBuilder.Permissions["bash"].Policy != skills.PolicyDeny {
		t.Fatalf("app_builder builtin metadata drifted: %+v", appBuilder)
	}
	gen := list["generative_ui"]
	if gen.Usable != "never" || gen.Permissions["widget_set"].Policy != skills.PolicyYolo || !strings.HasPrefix(gen.Body, "# Interactive widgets (generative_ui)") || !containsStr(gen.Provides, "generative_ui") {
		t.Fatalf("generative_ui conversion drifted: usable=%q provides=%v body=%q...", gen.Usable, gen.Provides, gen.Body[:min(40, len(gen.Body))])
	}
	genTalk := list["generative_ui_talk"]
	// The base grants widget_set as "yolo"; talk narrows one argument, so the
	// policy is restated as the concrete value a chain would have resolved to.
	if genTalk.Usable != "never" || genTalk.Permissions["widget_set"].Policy != skills.PolicyYolo || genTalk.Permissions["widget_set"].Args["src_file"] != skills.PolicyDeny || !containsStr(genTalk.Provides, "generative_ui_talk") {
		t.Fatalf("generative_ui_talk conversion drifted: %+v", genTalk)
	}
	// Agentic widgets are discoverable and self-activatable by the agent via
	// use_skill (usable: "yolo"), pinned to agentic sessions.
	if genAgentic := list["generative_ui_agentic"]; genAgentic.Usable != "yolo" || genAgentic.Mode != "agentic" || genAgentic.DisplayName != "Generative UI" || genAgentic.Icon != "iconoven:building-blocks" || !containsStr(genAgentic.Provides, "generative_ui_agentic") || genAgentic.Permissions["widget_read"].Policy != skills.PolicyDeny || genAgentic.Permissions["widget_edit"].Policy != skills.PolicyDeny || genAgentic.Permissions["widget_set"].Policy != skills.PolicyYolo {
		t.Fatalf("generative_ui_agentic conversion drifted: %+v", genAgentic)
	}
	wantSubskillIcons := map[string]string{
		"genui_games":       "iconoven:gamepad",
		"genui_dashboards":  "iconoven:chart-bar",
		"genui_engineering": "iconoven:cpu",
		"genui_ai_apps":     "iconoven:bot",
		"genui_forms":       "iconoven:clipboard-list",
		"genui_science":     "iconoven:flask",
		"genui_spatial":     "iconoven:compass",
		"genui_business":    "iconoven:briefcase",
		"genui_education":   "iconoven:book-open",
		"genui_creative":    "iconoven:palette",
		"genui_visualizers": "iconoven:orbit",
	}
	for name, wantIcon := range wantSubskillIcons {
		if got := list[name].Icon; got != wantIcon {
			t.Fatalf("%s icon = %q, want %q", name, got, wantIcon)
		}
	}
	if !isReservedBuiltinName("talk") || !isReservedBuiltinName("talk_base") || !isReservedBuiltinStem("talk") || !isReservedBuiltinStem("talk_base") {
		t.Fatal("reserved builtin checks failed for split talk/talk_base")
	}
	if src, ok := builtinSkillSourceByName("talk"); !ok || !strings.Contains(string(src.Data), `import talkBase from "skill:talk_base"`) {
		t.Fatalf("builtinSkillSourceByName(talk) unexpected: ok=%v src=%q", ok, string(src.Data))
	}
	// Text-only gated Gen-UI subskills: no extra tool permissions, usable:"yolo",
	// properly gated behind their parent Gen-UI skill(s).
	sharedSubskills := []string{
		"genui_visualizers", "genui_dashboards",
		"genui_ai_apps", "genui_forms", "genui_science", "genui_spatial",
		"genui_business", "genui_education", "genui_creative",
	}
	allSubskills := append([]string{"genui_games", "genui_engineering"}, sharedSubskills...)
	for _, name := range allSubskills {
		sk := list[name]
		if sk.Usable != "yolo" || !sk.IsGated() || len(sk.Permissions) != 0 || strings.TrimSpace(sk.Body) == "" {
			t.Fatalf("gated subskill %q drifted: usable=%q gated=%v perms=%v", name, sk.Usable, sk.IsGated(), sk.Permissions)
		}
	}
	if sk := list["genui_games"]; sk.Mode != "talk" || !containsStr(sk.Requires, "generative_ui_talk") {
		t.Fatalf("genui_games gating drifted: %+v", sk)
	}
	if sk := list["genui_engineering"]; sk.Mode != "agentic" || !containsStr(sk.Requires, "generative_ui_agentic") {
		t.Fatalf("genui_engineering gating drifted: %+v", sk)
	}
	for _, name := range sharedSubskills {
		sk := list[name]
		if sk.Mode != "" || !containsStr(sk.RequiresAny, "generative_ui_talk") || !containsStr(sk.RequiresAny, "generative_ui_agentic") {
			t.Fatalf("%s gating drifted: %+v", name, sk)
		}
	}
	for _, name := range []string{"plan", "learning"} {
		sk := list[name]
		if sk.Mode != "agentic" || sk.Permissions["write"].Policy != skills.PolicyDeny || sk.Permissions["edit"].Policy != skills.PolicyDeny {
			t.Fatalf("%s conversion drifted: %+v", name, sk)
		}
	}
	sub := list["subagents"]
	if sub.Base || sub.Mode != "agentic" || sub.Usable != "yolo" || sub.DisplayName != "Subagents" || sub.Icon != "iconoven:git-fork" || !containsStr(sub.Provides, "subagents") {
		t.Fatalf("subagents builtin drifted: %+v", sub)
	}
	for _, toolName := range []string{"invoke_subagent", "send_message", "await_subagents", "manage_subagents"} {
		if sub.Permissions[toolName].Policy != skills.PolicyYolo {
			t.Fatalf("subagents must grant %s yolo, got %+v", toolName, sub.Permissions[toolName])
		}
	}
	saGen := list["subagent_general"]
	if saGen.Usable != "never" || saGen.Mode != "agentic" || saGen.Permissions["question"].Policy != skills.PolicyDeny || saGen.Permissions["read"].Policy != skills.PolicyAsk || saGen.Permissions["write"].Policy != skills.PolicyAsk {
		t.Fatalf("subagent_general builtin drifted: %+v", saGen)
	}
	saExp := list["subagent_explore"]
	if saExp.Usable != "never" || saExp.Mode != "agentic" || saExp.Permissions["write"].Policy != skills.PolicyDeny || saExp.Permissions["edit"].Policy != skills.PolicyDeny || saExp.Permissions["question"].Policy != skills.PolicyDeny || saExp.Permissions["invoke_subagent"].Policy != skills.PolicyDeny || saExp.Permissions["read"].Policy != skills.PolicyAsk {
		t.Fatalf("subagent_explore builtin drifted: %+v", saExp)
	}
	sw := list["swarm"]
	if !sw.Base || sw.Order != 35 || sw.Mode != "agentic" || sw.Usable != "deny" || sw.DisplayName != "Swarm" || sw.Icon != "iconoven:network" || !containsStr(sw.Provides, "swarm") {
		t.Fatalf("swarm builtin drifted: %+v", sw)
	}
	for _, toolName := range []string{"swarm", "post_message", "read_board", "swarm_plan"} {
		if sw.Permissions[toolName].Policy != skills.PolicyYolo {
			t.Fatalf("swarm must grant %s yolo, got %+v", toolName, sw.Permissions[toolName])
		}
	}
	if sw.Permissions["swarm_wait"].Policy != skills.PolicyDeny {
		t.Fatalf("swarm must deny swarm_wait for coordinator, got %+v", sw.Permissions["swarm_wait"])
	}
	if sw.Permissions["invoke_subagent"].Policy != skills.PolicyDeny {
		t.Fatalf("swarm must deny invoke_subagent so coordinator never mixes Phase 1 & Phase 2 tools: %+v", sw.Permissions["invoke_subagent"])
	}
	swW := list["swarm_worker"]
	if swW.Usable != "never" || swW.Mode != "agentic" || swW.Permissions["question"].Policy != skills.PolicyDeny || swW.Permissions["invoke_subagent"].Policy != skills.PolicyDeny || swW.Permissions["post_message"].Policy != skills.PolicyYolo || swW.Permissions["swarm_wait"].Policy != skills.PolicyYolo {
		t.Fatalf("swarm_worker builtin drifted: %+v", swW)
	}
	swM := list["swarm_monitor"]
	if swM.Usable != "never" || swM.Mode != "agentic" || swM.Permissions["read_board"].Policy != skills.PolicyYolo || swM.Permissions["post_message"].Policy != skills.PolicyYolo || swM.Permissions["swarm_wait"].Policy != skills.PolicyYolo {
		t.Fatalf("swarm_monitor builtin drifted: %+v", swM)
	}
	for _, name := range []string{"build", "plan", "learning", "swarm", "swarm_worker"} {
		if list[name].Permissions["inspect_images"].Policy != skills.PolicyAsk {
			t.Fatalf("%s must inherit inspect_images: ask from agentic_base, got %+v", name, list[name].Permissions["inspect_images"])
		}
	}
	if swM.Permissions["write"].Policy != "" || swM.Permissions["bash"].Policy != "" {
		t.Fatalf("swarm_monitor must remain read-only: %+v", swM.Permissions)
	}
	algoSuite := []struct {
		name        string
		displayName string
		icon        string
		needles     []string
	}{
		{
			name:        "mnemonist",
			displayName: "Mnemonist Data Structures",
			icon:        "iconoven:database",
			needles:     []string{"KDTree", "BloomFilter", "Generative UI", "run_code", ".resize(0)"},
		},
		{
			name:        "graphology",
			displayName: "Graphology Graphs",
			icon:        "iconoven:share-nodes",
			needles:     []string{"DirectedGraph", "layoutForceAtlas2", "communitiesLouvain", "pagerank", "Generative UI", "run_code"},
		},
		{
			name:        "talisman",
			displayName: "Talisman NLP & Metrics",
			icon:        "iconoven:spell-check",
			needles:     []string{"jaroWinkler", "doubleMetaphone", "keyCollision", "minhash", "Generative UI", "run_code"},
		},
		{
			name:        "obliterator",
			displayName: "Obliterator Iterators",
			icon:        "iconoven:repeat",
			needles:     []string{"combinations", "permutations", "powerSet", "takeInto", "Generative UI", "run_code"},
		},
		{
			name:        "pandemonium",
			displayName: "Pandemonium Randomness",
			icon:        "iconoven:dice-pair",
			needles:     []string{"createCachedWeightedChoice", "shuffleInPlace", "geometricReservoirSample", "WeightedReservoirSampler", "Generative UI", "run_code"},
		},
	}
	for _, want := range algoSuite {
		sk := list[want.name]
		if sk.Base || sk.Mode != "" || sk.Usable != "yolo" || sk.DisplayName != want.displayName || sk.Icon != want.icon || len(sk.Permissions) != 0 || !containsStr(sk.Provides, want.name) {
			t.Fatalf("%s builtin metadata drifted: %+v", want.name, sk)
		}
		for _, needle := range want.needles {
			if !strings.Contains(sk.Body, needle) {
				t.Fatalf("%s builtin body missing %q", want.name, needle)
			}
		}
		if !strings.Contains(genTalk.Body, "`"+want.name+"`") {
			t.Fatalf("generative_ui_talk must list %s alongside talk Gen-UI subskills", want.name)
		}
		if !strings.Contains(gen.Body, `from "`+want.name+`"`) {
			t.Fatalf("generative_ui must document built-in offline %s import", want.name)
		}
	}
	if !strings.Contains(gen.Body, `"graphology-library"`) {
		t.Fatalf("generative_ui must document graphology-library alias")
	}
}

func containsStr(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

// Verifies the REAL embedded builtin skills end-to-end across Talk, Build,
// Plan, and Learning modes: Talk immediately unlocks Talk + shared subskills;
// Agentic modes discover generative_ui_agentic while hiding all subskills
// until generative_ui_agentic activates (and Plan/Learning stay read-only).
func TestBuiltinGenUISubskillGatingEndToEnd(t *testing.T) {
	t.Parallel()
	useBuiltinSkillRegistry(t)

	// Talk: talk active -> genui_games + all shared subskills unlocked immediately.
	sharedSubskills := []string{
		"genui_visualizers", "genui_dashboards",
		"genui_ai_apps", "genui_forms", "genui_science", "genui_spatial",
		"genui_business", "genui_education", "genui_creative",
	}
	algoSkills := []string{"mnemonist", "graphology", "talisman", "obliterator", "pandemonium"}
	talkSel := map[string]skills.SessionSkill{"talk": {Priority: 1, Active: true}}
	talkEff, err := skillRegistry().resolveSession(talkSel, "talk")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range append(append([]string{"genui_games"}, algoSkills...), sharedSubskills...) {
		if !talkEff.Listed[want] {
			t.Errorf("talk must list %q immediately: %+v", want, talkEff.Listed)
		}
	}
	for _, hidden := range []string{"generative_ui_agentic", "genui_engineering"} {
		if talkEff.Listed[hidden] {
			t.Errorf("talk must hide %q: %+v", hidden, talkEff.Listed)
		}
	}

	// Build, Plan, Learning: before & after generative_ui_agentic activation.
	allHiddenBefore := append([]string{"genui_games", "genui_engineering"}, sharedSubskills...)
	allWantAfter := append([]string{"generative_ui_agentic", "genui_engineering"}, sharedSubskills...)
	for _, modeSkill := range []string{"build", "plan", "learning"} {
		beforeSel := map[string]skills.SessionSkill{modeSkill: {Priority: 1, Active: true}}
		effBefore, err := skillRegistry().resolveSession(beforeSel, "agentic")
		if err != nil {
			t.Fatalf("%s before: %v", modeSkill, err)
		}
		if !effBefore.Listed["generative_ui_agentic"] {
			t.Errorf("%s must list generative_ui_agentic: %+v", modeSkill, effBefore.Listed)
		}
		for _, algo := range algoSkills {
			if !effBefore.Listed[algo] {
				t.Errorf("%s must list %s: %+v", modeSkill, algo, effBefore.Listed)
			}
		}
		for _, hidden := range allHiddenBefore {
			if effBefore.Listed[hidden] {
				t.Errorf("%s before genui must hide %q: %+v", modeSkill, hidden, effBefore.Listed)
			}
		}
		if effBefore.ToolDecision("widget_set") != skills.PolicyDeny {
			t.Errorf("%s before genui must not grant widget_set", modeSkill)
		}

		afterSel := map[string]skills.SessionSkill{
			modeSkill:               {Priority: 1, Active: true},
			"generative_ui_agentic": {Priority: 2, Active: true},
		}
		effAfter, err := skillRegistry().resolveSession(afterSel, "agentic")
		if err != nil {
			t.Fatalf("%s after: %v", modeSkill, err)
		}
		for _, want := range allWantAfter {
			if !effAfter.Listed[want] {
				t.Errorf("%s after genui must list %q: %+v", modeSkill, want, effAfter.Listed)
			}
		}
		if effAfter.Listed["genui_games"] {
			t.Errorf("%s must keep talk-only genui_games hidden", modeSkill)
		}
		if effAfter.ToolDecision("widget_set") != skills.PolicyYolo || effAfter.ToolDecision("widget_list") != skills.PolicyYolo || effAfter.ToolDecision("widget_lint") != skills.PolicyYolo {
			t.Errorf("%s after genui must grant widget_set/list/lint", modeSkill)
		}
		if effAfter.ToolDecision("widget_read") != skills.PolicyDeny || effAfter.ToolDecision("widget_edit") != skills.PolicyDeny {
			t.Errorf("%s after genui must keep widget_read/edit denied", modeSkill)
		}
		if modeSkill != "build" {
			if effAfter.ToolDecision("write") != skills.PolicyDeny || effAfter.ToolDecision("edit") != skills.PolicyDeny {
				t.Errorf("%s after genui must remain read-only for write/edit", modeSkill)
			}
		}
	}
}

// Builtin names are RESERVED: a user skill with the same NAME as a builtin
// is ignored entirely — builtins cannot be overridden from the skills
// directory. Distinct names merge.
func TestSkillStoreBuiltinsShadowDisk(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `export default { name: "build", description: "MINE", usable: "yolo", body: "my body" };`
	if err := os.WriteFile(filepath.Join(dir, "skills", "build.js"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	custom := `export default { name: "minha_skill", description: "custom", permissions: { read: "yolo" }, body: "custom body" };`
	if err := os.WriteFile(filepath.Join(dir, "skills", "minha.js"), []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}

	var store skillStore
	store.initFrom(dir)

	// The builtin wins: the user's same-name file must not change a byte
	// of it (compared against the embedded set itself, not a literal).
	builtins, _ := builtinSkills()
	want := builtins["build"]
	sk, ok := store.get("build")
	if !ok {
		t.Fatal("build missing")
	}
	if sk.Description != want.Description || sk.Body != want.Body {
		t.Fatalf("builtin must shadow the disk skill: got %+v, want builtin %+v", sk, want)
	}
	// The ignored override is reported, never applied silently.
	found := false
	for _, e := range store.loadErrors() {
		if strings.Contains(e.Error(), `"build"`) && strings.Contains(e.Error(), "builtin") {
			found = true
		}
	}
	if !found {
		t.Fatalf("shadowed user skill must surface a load error, got %v", store.loadErrors())
	}
	if _, ok := store.get("minha_skill"); !ok {
		t.Fatal("custom disk skill missing")
	}
	// Builtins without a same-name disk file are still merged in.
	if _, ok := store.get("agentic_base"); !ok {
		t.Fatal("unshadowed builtin must stay available")
	}
	// Builtins are never written to the machine's skills directory.
	entries, err := os.ReadDir(filepath.Join(dir, "skills"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("skills dir must hold only the user's files, got %d", len(entries))
	}
}

// Disk skills compose ON TOP of builtins: a disk file imports an embedded
// module by its stem, even though the builtin name stays reserved.
func TestSkillStoreDiskSkillImportsBuiltin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	combo := `
import agenticBase from "skill:agentic_base";

export default {
  ...agenticBase,
  name: "custom_combo",
  description: "combo over a builtin",
  usable: "ask",
  mode: "agentic",
  permissions: { ...agenticBase.permissions, edit: "deny" },
  body: agenticBase.body + "\ncombo body",
};
`
	if err := os.WriteFile(filepath.Join(dir, "skills", "combo.js"), []byte(combo), 0o644); err != nil {
		t.Fatal(err)
	}
	var store skillStore
	store.initFrom(dir)
	sk, ok := store.get("custom_combo")
	if !ok {
		t.Fatalf("disk combo missing (load errors: %v)", store.loadErrors())
	}
	if sk.Mode != "agentic" || sk.Permissions["read"].Policy != skills.PolicyAsk || sk.Permissions["edit"].Policy != skills.PolicyDeny {
		t.Fatalf("combo lost the imported base: %+v", sk)
	}
	if !strings.HasSuffix(sk.Body, "combo body") || !strings.Contains(sk.Body, "You are an expert autonomous AI software engineering agent") {
		t.Fatalf("combo body must concatenate the imported base body, got %q", sk.Body)
	}
}

// The embedded set must parse with the same module loader as disk skills
// (a syntax change in packages/skills breaks the builtins loudly).
func TestBuiltinSkillsFollowDiskParser(t *testing.T) {
	t.Parallel()
	list, errs := builtinSkills()
	if len(errs) > 0 {
		t.Fatalf("builtin parse errors: %v", errs)
	}
	for name, sk := range list {
		if sk.Name != name {
			t.Fatalf("builtin %q parses as %q", name, sk.Name)
		}
		if _, err := skills.UsableValue(sk, ""); err != nil {
			t.Fatalf("builtin %q: %v", name, err)
		}
	}
}

// Verifies Pillar 4 execution-discipline, run_code PTC guidance, staged
// swarm spawning, anti-polling, and non-paralyzing plan/completion contracts.
func TestBuiltinExecutionDisciplineAndStagedSwarmContracts(t *testing.T) {
	t.Parallel()
	list, errs := builtinSkills()
	if len(errs) > 0 {
		t.Fatalf("builtin parse errors: %v", errs)
	}

	// agentic_base grants run_code: ask (inherited by build, learning, swarm,
	// swarm_worker), while plan grants run_code: yolo (enforced read-only PTC)
	// and subagent_explore hard-denies run_code.
	for _, name := range []string{"agentic_base", "build", "learning", "swarm", "swarm_worker"} {
		if got := list[name].Permissions["run_code"].Policy; got != skills.PolicyAsk {
			t.Fatalf("%s must inherit run_code: ask, got %q", name, got)
		}
	}
	if got := list["plan"].Permissions["run_code"].Policy; got != skills.PolicyYolo {
		t.Fatalf("plan must grant run_code: yolo (read-only PTC), got %q", got)
	}
	if got := list["subagent_explore"].Permissions["run_code"].Policy; got != skills.PolicyDeny {
		t.Fatalf("subagent_explore must deny run_code, got %q", got)
	}

	// Execution discipline in agentic_base (inherited by build, plan, learning).
	agenticBody := list["agentic_base"].Body
	for _, needle := range []string{
		"PARALLEL BATCHING",
		"run_code",
		"readonly: true",
		"tools.read",
		"plain string",
		"symbols: true",
		"verification snippet",
	} {
		if !strings.Contains(agenticBody, needle) {
			t.Fatalf("agentic_base.js missing execution discipline guidance %q", needle)
		}
	}

	// Build reinforces direct entry, run_code PTC, and scoped verification.
	buildBody := list["build"].Body
	for _, needle := range []string{"parallel", "run_code", "readonly: true", "targeted tests"} {
		if !strings.Contains(buildBody, needle) {
			t.Fatalf("build.js missing guidance %q", needle)
		}
	}

	// Plan removes paralysis phrasing and guides concise, decision-complete plans.
	planBody := list["plan"].Body
	for _, forbidden := range []string{"nothing is left to inspect", "nothing left to inspect"} {
		if strings.Contains(planBody, forbidden) {
			t.Fatalf("plan.js must not contain paralysis wording %q", forbidden)
		}
	}
	for _, needle := range []string{"decision-complete", "run_code", "readonly: true", "tools.read", "unrequested enterprise boilerplate"} {
		if !strings.Contains(planBody, needle) {
			t.Fatalf("plan.js missing guidance %q", needle)
		}
	}

	// Swarm coordinator enforces staged waves, faithful scope calibration, and high-impact verification.
	swarmBody := list["swarm"].Body
	if strings.Contains(swarmBody, "intake/scouting/architecture") {
		t.Fatal("swarm.js must not include 'architecture' in Wave 1 intake/scouting slices")
	}
	for _, needle := range []string{
		"STAGED / PHASED SPAWNING",
		"KICKOFF <= 45 SECONDS",
		".pdf",
		"2 parallel Wave 1 scouts",
		"NO MULTI-DOC SPECIFICATION WATERFALLS",
		"Wave 1",
		"Wave 2",
		"Wave 3",
		"FAITHFUL SCOPE CALIBRATION",
		"real functional, visual, API, security, and architectural defects",
		"run_code",
		"readonly: true",
	} {
		if !strings.Contains(swarmBody, needle) {
			t.Fatalf("swarm.js missing required staged-swarm rule %q", needle)
		}
	}

	// Swarm workers enforce parallel batching, native tools, anti-polling, and no duplicate scouting.
	workerBody := list["swarm_worker"].Body
	for _, needle := range []string{
		"Parallel Batching",
		"readonly: true",
		"tools.read",
		"symbols: true",
		"Never Duplicate Upstream Scouting",
		"Reuse Pre-Installed Environment Tools",
		"PLAYWRIGHT_MODULE",
		"CHROMIUM_PATH",
		"Proportional Exploration & Clean Source First",
		"NEVER Poll",
		"sleep",
		"ls`/`test`/`find`",
		"swarm_wait",
	} {
		if !strings.Contains(workerBody, needle) {
			t.Fatalf("swarm_worker.js missing required worker discipline rule %q", needle)
		}
	}

	// Completion tool removes paralysis phrasing while keeping crisp mode contracts.
	planDesc := (&tools.FinishEntireRequestTool{Mode: "plan"}).Description()
	if strings.Contains(planDesc, "nothing left to inspect") || !strings.Contains(planDesc, "decision-complete") {
		t.Fatalf("plan finish_entire_request description unexpected: %q", planDesc)
	}
	learnDesc := (&tools.FinishEntireRequestTool{Mode: "learning"}).Description()
	if strings.Contains(learnDesc, "nothing left to run") || !strings.Contains(learnDesc, "guiding question") {
		t.Fatalf("learning finish_entire_request description unexpected: %q", learnDesc)
	}
	buildDesc := (&tools.FinishEntireRequestTool{Mode: "build"}).Description()
	if !strings.Contains(buildDesc, "all requested changes implemented") || !strings.Contains(buildDesc, "final_message_to_user") {
		t.Fatalf("build finish_entire_request description unexpected: %q", buildDesc)
	}
}
