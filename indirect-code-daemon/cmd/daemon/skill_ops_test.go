package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/skills"
)

func (e *pluginsTestEnv) sendWSAndWait(t *testing.T, payload map[string]any, wantType, reqID string) map[string]any {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal ws payload: %v", err)
	}
	e.server.dispatch(b)
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-e.evCh:
			if stringField(ev, "type") != wantType {
				continue
			}
			if reqID != "" && stringField(ev, "requestId") != reqID {
				continue
			}
			return ev
		case <-deadline:
			t.Fatalf("timed out waiting for WS event type=%q requestId=%q", wantType, reqID)
		}
	}
}

func (e *pluginsTestEnv) pullConfigItem(t *testing.T) map[string]any {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"type": "pull", "id": "cfg-1", "collection": "config"})
	e.server.dispatch(b)
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-e.evCh:
			if stringField(ev, "type") != "pull-response" || stringField(ev, "collection") != "config" {
				continue
			}
			items, _ := ev["items"].([]any)
			if len(items) == 0 {
				t.Fatalf("empty config pull items: %+v", ev)
			}
			item, _ := items[0].(map[string]any)
			return item
		case <-deadline:
			t.Fatalf("timed out waiting for pull-response config")
		}
	}
}

func TestSkillsRPCsValidateUpsertDeleteEnableAndDetail(t *testing.T) {

	env := newPluginsTestEnv(t)
	defer env.close()

	// 1. skill_validate: valid custom base skill extending agentic_base
	validBaseSrc := `
import base from "skill:agentic_base";
export default {
  ...base,
  name: "architect",
  displayName: "System Architect",
  description: "Architecture-focused base skill",
  mode: "agentic",
  base: true,
  usable: "deny",
  icon: "Compass",
  order: 25,
  permissions: { ...base.permissions, write: "deny" },
  body: "Think in boundaries.\n" + base.body,
};`
	valEv := env.sendWSAndWait(t, map[string]any{
		"type":      "skill_validate",
		"requestId": "val-1",
		"stem":      "architect",
		"source":    validBaseSrc,
	}, "skill_validation_result", "val-1")
	if !boolField(valEv, "ok") {
		t.Fatalf("skill_validate valid base failed: %+v", valEv)
	}
	preview, _ := valEv["skill"].(map[string]any)
	if preview == nil || stringField(preview, "name") != "architect" || stringField(preview, "icon") != "iconoven:compass" ||
		stringField(preview, "displayName") != "System Architect" || !boolField(preview, "base") {
		t.Fatalf("unexpected skill_validate preview: %+v", preview)
	}
	if imps, _ := preview["imports"].([]any); len(imps) != 1 || imps[0] != "agentic_base" {
		t.Fatalf("expected imports=[agentic_base], got %+v", preview["imports"])
	}

	// 2. skill_validate: spread-trap, reserved builtin stem/name, Windows device names, ':', size cap, non-UTF-8
	badValidations := []struct {
		name    string
		stem    string
		source  string
		wantSub string
	}{
		{
			name:    "spread-trap addon extending build",
			stem:    "my_addon",
			source:  `import build from "skill:build"; export default { ...build, name: "my_addon", description: "d", usable: "ask" };`,
			wantSub: "base: false",
		},
		{
			name:    "reserved builtin stem",
			stem:    "build",
			source:  `export default { name: "custom_x", description: "d" };`,
			wantSub: "reserved by a built-in",
		},
		{
			name:    "reserved builtin name",
			stem:    "shadow_talk",
			source:  `export default { name: "talk", description: "d" };`,
			wantSub: "reserved by a built-in",
		},
		{
			name:    "windows reserved device name",
			stem:    "con",
			source:  `export default { name: "x", description: "d" };`,
			wantSub: "reserved device name",
		},
		{
			name:    "windows com1 device name",
			stem:    "com1",
			source:  `export default { name: "x", description: "d" };`,
			wantSub: "reserved device name",
		},
		{
			name:    "colon in skill name",
			stem:    "ns_bad",
			source:  `export default { name: "foo:bar", description: "d" };`,
			wantSub: "cannot contain ':'",
		},
		{
			name:    "oversized >128KiB source",
			stem:    "huge_skill",
			source:  `export default { name: "huge", description: "d", body: "` + strings.Repeat("a", 128*1024+64) + `" };`,
			wantSub: "too large",
		},
		{
			name:    "path traversal stem",
			stem:    "../evil",
			source:  `export default { name: "evil", description: "d" };`,
			wantSub: "invalid skill stem",
		},
	}
	for i, tc := range badValidations {
		reqID := "val-bad-" + string(rune('a'+i))
		ev := env.sendWSAndWait(t, map[string]any{
			"type":      "skill_validate",
			"requestId": reqID,
			"stem":      tc.stem,
			"source":    tc.source,
		}, "skill_validation_result", reqID)
		if boolField(ev, "ok") {
			t.Fatalf("%s: expected ok=false, got %+v", tc.name, ev)
		}
		errs, _ := ev["errors"].([]any)
		joined := ""
		for _, e := range errs {
			joined += " " + e.(string)
		}
		if !strings.Contains(joined, tc.wantSub) {
			t.Fatalf("%s: errors %q do not contain %q", tc.name, joined, tc.wantSub)
		}
	}

	// 3. skill_upsert: createOnly=true creates file atomically; second createOnly=true fails
	upEv := env.sendWSAndWait(t, map[string]any{
		"type":       "skill_upsert",
		"requestId":  "up-1",
		"stem":       "architect",
		"source":     validBaseSrc,
		"createOnly": true,
	}, "skill_action_result", "up-1")
	if !boolField(upEv, "ok") || stringField(upEv, "name") != "architect" || stringField(upEv, "action") != "upsert" {
		t.Fatalf("skill_upsert create failed: %+v", upEv)
	}
	upDup := env.sendWSAndWait(t, map[string]any{
		"type":       "skill_upsert",
		"requestId":  "up-dup",
		"stem":       "architect",
		"source":     validBaseSrc,
		"createOnly": true,
	}, "skill_action_result", "up-dup")
	if boolField(upDup, "ok") || !strings.Contains(stringField(upDup, "error"), "already exists") {
		t.Fatalf("expected createOnly collision error, got %+v", upDup)
	}

	// Upsert with bad JS must NOT write file to disk.
	upBad := env.sendWSAndWait(t, map[string]any{
		"type":      "skill_upsert",
		"requestId": "up-bad",
		"stem":      "broken_never_written",
		"source":    `export default { name: "broken" };`, // missing description
	}, "skill_action_result", "up-bad")
	if boolField(upBad, "ok") {
		t.Fatalf("expected broken upsert to fail: %+v", upBad)
	}
	if _, err := os.Stat(filepath.Join(env.dataDir, "skills", "broken_never_written.js")); !os.IsNotExist(err) {
		t.Fatal("failed skill_upsert must not write to disk")
	}

	// 4. pull config verifies metadata, skillTemplates, and builtins always enabled
	cfgItem := env.pullConfigItem(t)
	skMap, _ := cfgItem["skills"].(map[string]any)
	archEntry, _ := skMap["architect"].(map[string]any)
	if archEntry == nil || !boolField(archEntry, "base") || !boolField(archEntry, "editable") ||
		!boolField(archEntry, "deletable") || !boolField(archEntry, "canDisable") || !boolField(archEntry, "enabled") ||
		stringField(archEntry, "icon") != "iconoven:compass" || stringField(archEntry, "stem") != "architect" {
		t.Fatalf("pull config architect entry mismatch: %+v", archEntry)
	}
	if _, hasParent := archEntry["parentEnabled"]; hasParent {
		t.Fatalf("non-plugin skill must omit parentEnabled: %+v", archEntry)
	}
	buildEntry, _ := skMap["build"].(map[string]any)
	if buildEntry == nil || !boolField(buildEntry, "base") || boolField(buildEntry, "editable") ||
		boolField(buildEntry, "deletable") || boolField(buildEntry, "canDisable") || !boolField(buildEntry, "enabled") {
		t.Fatalf("pull config build entry mismatch: %+v", buildEntry)
	}
	learningEntry, _ := skMap["learning"].(map[string]any)
	if learningEntry == nil || !boolField(learningEntry, "silentNotify") {
		t.Fatalf("pull config learning missing silentNotify: %+v", learningEntry)
	}
	templates, _ := cfgItem["skillTemplates"].([]any)
	foundAgenticBase, foundTalkBase := false, false
	for _, rawT := range templates {
		tm, _ := rawT.(map[string]any)
		if stringField(tm, "stem") == "agentic_base" {
			foundAgenticBase = true
		}
		if stringField(tm, "stem") == "talk_base" {
			foundTalkBase = true
		}
	}
	if !foundAgenticBase || !foundTalkBase {
		t.Fatalf("skillTemplates missing agentic_base/talk_base: %+v", templates)
	}

	// 5. skill_set_enabled: built-ins MUST ALWAYS BE REJECTED; standalone toggles cleanly & does NOT change configRevision!
	revBefore := configRevision(env.cfg.load())
	disBuiltin := env.sendWSAndWait(t, map[string]any{
		"type":      "skill_set_enabled",
		"requestId": "dis-b",
		"name":      "build",
		"enabled":   false,
	}, "skill_action_result", "dis-b")
	if boolField(disBuiltin, "ok") {
		t.Fatalf("built-in skill must NEVER be disableable: %+v", disBuiltin)
	}
	// Even if a stale builtin entry were forced into DisabledSkills, skillStore ignores it!
	skillRegistry().setDisabledSkills(map[string]bool{"build": true, "talk": true})
	if _, ok := skillRegistry().get("build"); !ok {
		t.Fatal("skillStore must structurally ignore stale DisabledSkills entries for builtins")
	}

	disArch := env.sendWSAndWait(t, map[string]any{
		"type":      "skill_set_enabled",
		"requestId": "dis-a",
		"name":      "architect",
		"enabled":   false,
	}, "skill_action_result", "dis-a")
	if !boolField(disArch, "ok") {
		t.Fatalf("disabling standalone skill failed: %+v", disArch)
	}
	if _, ok := skillRegistry().get("architect"); ok {
		t.Fatal("disabled standalone skill must be excluded from runtime skillRegistry().get()")
	}
	if revAfter := configRevision(env.cfg.load()); revAfter != revBefore {
		t.Fatalf("toggling DisabledSkills mutated configRevision: %s -> %s", revBefore, revAfter)
	}
	cfgAfterDis := env.pullConfigItem(t)
	skMapAfterDis, _ := cfgAfterDis["skills"].(map[string]any)
	if archDis, _ := skMapAfterDis["architect"].(map[string]any); archDis == nil || boolField(archDis, "enabled") {
		t.Fatalf("pull config must still list disabled standalone skill with enabled=false: %+v", archDis)
	}

	// 6. Rename via skill_upsert(previousStem) cleans up old file and preserves/updates enabled state
	renamedSrc := strings.ReplaceAll(validBaseSrc, `name: "architect"`, `name: "chief_architect"`)
	renEv := env.sendWSAndWait(t, map[string]any{
		"type":         "skill_upsert",
		"requestId":    "ren-1",
		"stem":         "chief_architect",
		"previousStem": "architect",
		"source":       renamedSrc,
		"enabled":      true,
	}, "skill_action_result", "ren-1")
	if !boolField(renEv, "ok") || stringField(renEv, "name") != "chief_architect" {
		t.Fatalf("rename skill_upsert failed: %+v", renEv)
	}
	if _, err := os.Stat(filepath.Join(env.dataDir, "skills", "architect.js")); !os.IsNotExist(err) {
		t.Fatal("rename must remove previousStem file")
	}
	if _, ok := skillRegistry().get("chief_architect"); !ok {
		t.Fatal("renamed + re-enabled skill missing from runtime store")
	}

	// 7. get_skill_detail: builtin, standalone, AND broken standalone file (no absolute host paths!)
	detBuiltin := env.sendWSAndWait(t, map[string]any{
		"type":      "get_skill_detail",
		"requestId": "det-b",
		"name":      "talk",
	}, "skill_detail", "det-b")
	bDet, _ := detBuiltin["detail"].(map[string]any)
	if bDet == nil || stringField(bDet, "file") != "builtin/talk.js" || stringField(bDet, "source") != "builtin" ||
		boolField(bDet, "editable") || boolField(bDet, "canDisable") || !boolField(bDet, "enabled") ||
		!strings.Contains(stringField(bDet, "sourceCode"), `skill:talk_base`) {
		t.Fatalf("unexpected builtin detail: %+v", bDet)
	}

	detCustom := env.sendWSAndWait(t, map[string]any{
		"type":      "get_skill_detail",
		"requestId": "det-c",
		"name":      "chief_architect",
	}, "skill_detail", "det-c")
	cDet, _ := detCustom["detail"].(map[string]any)
	if cDet == nil || stringField(cDet, "file") != "skills/chief_architect.js" || filepath.IsAbs(stringField(cDet, "file")) ||
		!boolField(cDet, "editable") || !boolField(cDet, "deletable") || !boolField(cDet, "canDisable") ||
		!strings.Contains(stringField(cDet, "sourceCode"), "chief_architect") {
		t.Fatalf("unexpected custom detail: %+v", cDet)
	}

	// Write a broken standalone file on disk, reload, check skillFileErrors + get_skill_detail(stem) + skill_delete(stem)
	brokenPath := filepath.Join(env.dataDir, "skills", "broken_one.js")
	if err := os.WriteFile(brokenPath, []byte(`export default { name: "broken_one" };`), 0o600); err != nil {
		t.Fatal(err)
	}
	skillRegistry().reload()
	cfgBroken := env.pullConfigItem(t)
	fileErrs, _ := cfgBroken["skillFileErrors"].([]any)
	if len(fileErrs) != 1 {
		t.Fatalf("expected 1 skillFileErrors entry, got %+v", fileErrs)
	}
	fe0, _ := fileErrs[0].(map[string]any)
	if stringField(fe0, "stem") != "broken_one" || stringField(fe0, "file") != "skills/broken_one.js" ||
		!boolField(fe0, "editable") || !boolField(fe0, "deletable") {
		t.Fatalf("unexpected skillFileErrors[0]: %+v", fe0)
	}
	detBroken := env.sendWSAndWait(t, map[string]any{
		"type":      "get_skill_detail",
		"requestId": "det-broken",
		"stem":      "broken_one",
	}, "skill_detail", "det-broken")
	brDet, _ := detBroken["detail"].(map[string]any)
	if brDet == nil || stringField(brDet, "loadError") == "" || stringField(brDet, "file") != "skills/broken_one.js" {
		t.Fatalf("broken file detail mismatch: %+v", brDet)
	}

	// 8. skill_delete: rejects builtins, deletes broken file by stem and standalone by name
	delBuiltin := env.sendWSAndWait(t, map[string]any{
		"type":      "skill_delete",
		"requestId": "del-b",
		"name":      "build",
	}, "skill_action_result", "del-b")
	if boolField(delBuiltin, "ok") {
		t.Fatalf("builtin delete must fail: %+v", delBuiltin)
	}
	delBroken := env.sendWSAndWait(t, map[string]any{
		"type":      "skill_delete",
		"requestId": "del-broken",
		"stem":      "broken_one",
	}, "skill_action_result", "del-broken")
	if !boolField(delBroken, "ok") {
		t.Fatalf("deleting broken file by stem failed: %+v", delBroken)
	}
	if _, err := os.Stat(brokenPath); !os.IsNotExist(err) {
		t.Fatal("broken_one.js was not removed")
	}

	// Symlink guard on upsert & delete
	outside := filepath.Join(t.TempDir(), "escape.js")
	if err := os.WriteFile(outside, []byte(`export default { name: "esc", description: "d" };`), 0o600); err != nil {
		t.Fatal(err)
	}
	symPath := filepath.Join(env.dataDir, "skills", "sym_skill.js")
	if err := os.Symlink(outside, symPath); err == nil {
		upSym := env.sendWSAndWait(t, map[string]any{
			"type":      "skill_upsert",
			"requestId": "up-sym",
			"stem":      "sym_skill",
			"source":    `export default { name: "sym_skill", description: "d" };`,
		}, "skill_action_result", "up-sym")
		if boolField(upSym, "ok") {
			t.Fatalf("symlink skill_upsert must fail: %+v", upSym)
		}
		delSym := env.sendWSAndWait(t, map[string]any{
			"type":      "skill_delete",
			"requestId": "del-sym",
			"stem":      "sym_skill",
		}, "skill_action_result", "del-sym")
		if boolField(delSym, "ok") {
			t.Fatalf("symlink skill_delete must fail: %+v", delSym)
		}
		_ = os.Remove(symPath)
	}

	delCustom := env.sendWSAndWait(t, map[string]any{
		"type":      "skill_delete",
		"requestId": "del-c",
		"name":      "chief_architect",
	}, "skill_action_result", "del-c")
	if !boolField(delCustom, "ok") {
		t.Fatalf("deleting standalone skill failed: %+v", delCustom)
	}
	if _, ok := skillRegistry().get("chief_architect"); ok {
		t.Fatal("deleted standalone skill must be removed from runtime store")
	}
}

func TestPluginSkillsVisibilityBatchToggleUninstallAndWorkspaceBaseRejection(t *testing.T) {

	env := newPluginsTestEnv(t)
	defer env.close()

	// Install a global plugin with 2 skills (one base: true, one addon)
	plDir := filepath.Join(env.rootDir, "plugins", "acme-pack")
	if err := os.MkdirAll(filepath.Join(plDir, "skills"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plDir, "plugin.json"), []byte(`{
		"schemaVersion": 1,
		"name": "acme",
		"displayName": "Acme Pack",
		"version": "1.0.0",
		"description": "Test plugin"
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plDir, "skills", "helper.js"), []byte(`
export default {
  name: "helper",
  description: "Acme helper addon",
  usable: "yolo",
  mode: "agentic",
  icon: "iconoven:sparkles",
  body: "Help cleanly.",
};`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plDir, "skills", "reviewer.js"), []byte(`
import base from "skill:agentic_base";
export default {
  ...base,
  name: "reviewer",
  description: "Acme base reviewer",
  base: true,
  usable: "deny",
  mode: "agentic",
  icon: "iconoven:shield-check",
  body: "Review only.\n" + base.body,
};`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = env.server.sendPluginsCall(pluginsRefreshMsg{Notify: false}, 5*time.Second)

	// Both global plugin skills load into runtime (global plugins CAN define base: true).
	if _, ok := skillRegistry().get("acme:helper"); !ok {
		t.Fatal("acme:helper missing from runtime store")
	}
	if sk, ok := skillRegistry().get("acme:reviewer"); !ok || !sk.Base {
		t.Fatalf("global plugin base skill acme:reviewer failed to load: ok=%v sk=%+v", ok, sk)
	}

	// 1. skill_set_plugin_enabled_all(enabled: false) disables all skills in one atomic write.
	batchDis := env.sendWSAndWait(t, map[string]any{
		"type":      "skill_set_plugin_enabled_all",
		"requestId": "batch-dis",
		"pluginDir": "acme-pack",
		"enabled":   false,
	}, "skill_action_result", "batch-dis")
	if !boolField(batchDis, "ok") {
		t.Fatalf("batch disable failed: %+v", batchDis)
	}
	if _, ok := skillRegistry().get("acme:helper"); ok {
		t.Fatal("acme:helper must be out of runtime store after batch disable")
	}
	if _, ok := skillRegistry().get("acme:reviewer"); ok {
		t.Fatal("acme:reviewer must be out of runtime store after batch disable")
	}
	cfgBatch := env.pullConfigItem(t)
	skBatch, _ := cfgBatch["skills"].(map[string]any)
	hEntry, _ := skBatch["acme:helper"].(map[string]any)
	if hEntry == nil || boolField(hEntry, "enabled") || !boolField(hEntry, "parentEnabled") || !boolField(hEntry, "skillDisabled") || !boolField(hEntry, "canDisable") {
		t.Fatalf("acme:helper entry after batch disable mismatch: %+v", hEntry)
	}

	// Re-enable all via batch toggle.
	batchEn := env.sendWSAndWait(t, map[string]any{
		"type":      "skill_set_plugin_enabled_all",
		"requestId": "batch-en",
		"pluginDir": "acme-pack",
		"enabled":   true,
	}, "skill_action_result", "batch-en")
	if !boolField(batchEn, "ok") {
		t.Fatalf("batch enable failed: %+v", batchEn)
	}
	if _, ok := skillRegistry().get("acme:helper"); !ok {
		t.Fatal("acme:helper must return to runtime store after batch enable")
	}

	// 2. Disable parent plugin -> skills vanish from runtime, stay visible in pull config & get_skill_detail with parentEnabled=false!
	// First individually disable acme:reviewer so we can verify skillDisabled persists and uninstall prunes it.
	_ = env.sendWSAndWait(t, map[string]any{
		"type":      "skill_set_enabled",
		"requestId": "dis-rev",
		"name":      "acme:reviewer",
		"enabled":   false,
	}, "skill_action_result", "dis-rev")

	plDis := env.sendWSAndWait(t, map[string]any{
		"type":      "plugin_set_enabled",
		"requestId": "pl-dis",
		"dir":       "acme-pack",
		"scope":     "global",
		"enabled":   false,
	}, "plugin_action_result", "pl-dis")
	if !boolField(plDis, "ok") {
		t.Fatalf("disabling global plugin failed: %+v", plDis)
	}
	if _, ok := skillRegistry().get("acme:helper"); ok {
		t.Fatal("disabled global plugin skill must NOT stay in runtime store")
	}
	cfgPlDis := env.pullConfigItem(t)
	skPlDis, _ := cfgPlDis["skills"].(map[string]any)
	helperDis, _ := skPlDis["acme:helper"].(map[string]any)
	if helperDis == nil || boolField(helperDis, "enabled") || boolField(helperDis, "parentEnabled") || boolField(helperDis, "skillDisabled") || !boolField(helperDis, "canDisable") {
		t.Fatalf("disabled parent plugin skill entry mismatch: %+v", helperDis)
	}
	revDis, _ := skPlDis["acme:reviewer"].(map[string]any)
	if revDis == nil || boolField(revDis, "enabled") || boolField(revDis, "parentEnabled") || !boolField(revDis, "skillDisabled") {
		t.Fatalf("disabled parent + individually disabled skill mismatch: %+v", revDis)
	}

	// Enabling a skill or batch-toggling while parent plugin is disabled MUST be rejected.
	enBlocked := env.sendWSAndWait(t, map[string]any{
		"type":      "skill_set_enabled",
		"requestId": "en-blocked",
		"name":      "acme:reviewer",
		"enabled":   true,
	}, "skill_action_result", "en-blocked")
	if boolField(enBlocked, "ok") {
		t.Fatalf("enabling skill under disabled parent plugin must fail: %+v", enBlocked)
	}
	batchBlocked := env.sendWSAndWait(t, map[string]any{
		"type":      "skill_set_plugin_enabled_all",
		"requestId": "batch-blocked",
		"pluginDir": "acme-pack",
		"enabled":   true,
	}, "skill_action_result", "batch-blocked")
	if boolField(batchBlocked, "ok") {
		t.Fatalf("batch toggle under disabled parent plugin must fail: %+v", batchBlocked)
	}

	// get_skill_detail works for disabled global plugin skill with relative file path.
	detPl := env.sendWSAndWait(t, map[string]any{
		"type":      "get_skill_detail",
		"requestId": "det-pl",
		"name":      "acme:helper",
	}, "skill_detail", "det-pl")
	pDet, _ := detPl["detail"].(map[string]any)
	if pDet == nil || stringField(pDet, "file") != "plugins/acme-pack/skills/helper.js" ||
		boolField(pDet, "enabled") || boolField(pDet, "parentEnabled") || stringField(pDet, "pluginNs") != "acme" ||
		!strings.Contains(stringField(pDet, "sourceCode"), "Acme helper addon") {
		t.Fatalf("disabled plugin skill detail mismatch: %+v", pDet)
	}

	// get_plugin_detail carries base, icon, enabled, parentEnabled, skillDisabled, canDisable.
	plDetail := env.sendWSAndWait(t, map[string]any{
		"type":      "get_plugin_detail",
		"requestId": "pl-det",
		"dir":       "acme-pack",
		"scope":     "global",
	}, "plugin_detail", "pl-det")
	detailObj, _ := plDetail["detail"].(map[string]any)
	plSkills, _ := detailObj["skills"].([]any)
	if len(plSkills) != 2 {
		t.Fatalf("expected 2 plugin detail skills, got %+v", plSkills)
	}
	foundRev := false
	for _, rawSk := range plSkills {
		m, _ := rawSk.(map[string]any)
		if stringField(m, "name") == "acme:reviewer" {
			foundRev = true
			if !boolField(m, "base") || stringField(m, "icon") != "iconoven:shield-check" ||
				boolField(m, "enabled") || boolField(m, "parentEnabled") || !boolField(m, "skillDisabled") || !boolField(m, "canDisable") {
				t.Fatalf("plugin_detail skill metadata mismatch: %+v", m)
			}
		}
	}
	if !foundRev {
		t.Fatal("acme:reviewer missing from get_plugin_detail")
	}

	// 3. Uninstalling the plugin prunes acme:* entries from DaemonConfig.DisabledSkills.
	uninst := env.sendWSAndWait(t, map[string]any{
		"type":      "plugin_uninstall",
		"requestId": "uninst-1",
		"dir":       "acme-pack",
		"scope":     "global",
	}, "plugin_action_result", "uninst-1")
	if !boolField(uninst, "ok") {
		t.Fatalf("plugin_uninstall failed: %+v", uninst)
	}
	if env.cfg.load().DisabledSkills["acme:reviewer"] {
		t.Fatalf("plugin_uninstall did not prune DisabledSkills: %+v", env.cfg.load().DisabledSkills)
	}

	// 4. Workspace plugin MUST reject base: true skills with a clear load error (and untrusted WS plugins never execute JS).
	wsDir := t.TempDir()
	wsPlDir := filepath.Join(wsDir, ".indirect", "plugins", "ws-pack")
	if err := os.MkdirAll(filepath.Join(wsPlDir, "skills"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsPlDir, "plugin.json"), []byte(`{
		"schemaVersion": 1,
		"name": "wspack",
		"version": "1.0.0",
		"description": "WS plugin"
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsPlDir, "skills", "bad_base.js"), []byte(`
import base from "skill:agentic_base";
export default {
  ...base,
  name: "bad_base",
  description: "Illegal workspace base",
  base: true,
  usable: "deny",
  mode: "agentic",
};`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsPlDir, "skills", "good_addon.js"), []byte(`
export default {
  name: "good_addon",
  description: "Allowed workspace addon",
  usable: "yolo",
  mode: "agentic",
  body: "ok",
};`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Before trusting the workspace, its plugin JS MUST NOT execute or leak into skillErrors/skills.
	env.plugins.RefreshWorkspace(wsDir)
	for _, msg := range skillLoadErrors() {
		if strings.Contains(msg, "wspack") {
			t.Fatalf("untrusted workspace plugin JS must never execute before trust: %v", skillLoadErrors())
		}
	}
	if untrustedStore := skillRegistry().allWithWorkspace(env.plugins, wsDir); len(untrustedStore["wspack:good_addon"].Name) > 0 {
		t.Fatal("untrusted workspace plugin skill must not enter runtime store")
	}

	// Trust the workspace so the workspace plugin loads.
	trustEv := env.sendWSAndWait(t, map[string]any{
		"type":      "set_workspace_trust",
		"requestId": "trust-1",
		"path":      wsDir,
		"trusted":   true,
	}, "workspace_trust_updated", "trust-1")
	if !boolField(trustEv, "ok") {
		t.Fatalf("trust workspace failed: %+v", trustEv)
	}
	wsStore := skillRegistry().allWithWorkspace(env.plugins, wsDir)
	if _, ok := wsStore["wspack:good_addon"]; !ok {
		t.Fatalf("allowed workspace addon skill missing from wsStore: %v", wsStore)
	}
	if _, ok := wsStore["wspack:bad_base"]; ok {
		t.Fatal("workspace plugin base: true skill MUST be rejected")
	}
	foundErr := false
	for _, msg := range skillLoadErrors() {
		if strings.Contains(msg, "base: true") && strings.Contains(msg, "wspack") {
			foundErr = true
			break
		}
	}
	if !foundErr {
		t.Fatalf("expected workspace base: true rejection in skillErrors, got %v", skillLoadErrors())
	}
}

func TestSessionBaseSkillMutualExclusionImmutableModeAndTalkHomeCWD(t *testing.T) {

	env := newPluginsTestEnv(t)
	defer env.close()

	// Add a custom agentic base skill and a disabled standalone addon.
	customBase := `
import base from "skill:agentic_base";
export default {
  ...base,
  name: "custom_agentic",
  description: "Custom agentic base",
  mode: "agentic",
  base: true,
  usable: "deny",
  body: "Custom base.\n" + base.body,
};`
	disabledAddon := `
export default {
  name: "dis_addon",
  description: "Disabled addon",
  mode: "agentic",
  usable: "yolo",
  body: "Disabled.",
};`
	_ = env.sendWSAndWait(t, map[string]any{
		"type": "skill_upsert", "requestId": "u1", "stem": "custom_agentic", "source": customBase,
	}, "skill_action_result", "u1")
	_ = env.sendWSAndWait(t, map[string]any{
		"type": "skill_upsert", "requestId": "u2", "stem": "dis_addon", "source": disabledAddon,
	}, "skill_action_result", "u2")

	// 1. Talk session forces cwd = $HOME even when a non-home directory is requested.
	otherDir := t.TempDir()
	talkEv := env.sendWSAndWait(t, map[string]any{
		"type":      "create_session",
		"requestId": "cs-talk",
		"cwd":       otherDir,
		"options": map[string]any{
			"mode": "talk",
			"skills": []map[string]any{
				{"name": "talk"},
				{"name": "build"}, // wrong mode base skill must be dropped
			},
		},
	}, "session_created", "cs-talk")
	talkSess, _ := talkEv["session"].(map[string]any)
	home, _ := os.UserHomeDir()
	homeAbs, _ := filepath.Abs(home)
	if gotCWD := stringField(talkSess, "cwd"); !strings.EqualFold(filepath.Clean(gotCWD), filepath.Clean(homeAbs)) {
		t.Fatalf("talk session cwd = %q, want Home %q", gotCWD, homeAbs)
	}
	talkSkills, _ := talkSess["skills"].(map[string]any)
	if _, hasBuild := talkSkills["build"]; hasBuild {
		t.Fatalf("talk session must drop agentic base skill build: %+v", talkSkills)
	}

	// 2. Agentic session creation clamps multiple base skills to at most 1 (priority 1).
	wsDir := t.TempDir()
	agEv := env.sendWSAndWait(t, map[string]any{
		"type":      "create_session",
		"requestId": "cs-ag",
		"cwd":       wsDir,
		"options": map[string]any{
			"mode": "agentic",
			"skills": []map[string]any{
				{"name": "dis_addon"},
				{"name": "build"},
				{"name": "plan"}, // extra base skill must be dropped!
			},
		},
	}, "session_created", "cs-ag")
	agSess, _ := agEv["session"].(map[string]any)
	sid := stringField(agSess, "id")
	agSkills, _ := agSess["skills"].(map[string]any)
	if _, hasPlan := agSkills["plan"]; hasPlan {
		t.Fatalf("createSession must drop second base skill plan: %+v", agSkills)
	}
	buildSt, _ := agSkills["build"].(map[string]any)
	if buildSt == nil || int(buildSt["priority"].(float64)) != 1 {
		t.Fatalf("build base skill must be pinned at priority 1: %+v", agSkills)
	}

	// 3. Configure session CANNOT mutate rec.Options.Mode (locked immutable after creation).
	res := env.sessions.route(sid, true)
	if res.Error != "" {
		t.Fatalf("route session failed: %s", res.Error)
	}
	res.Inbox <- Envelope{SessionID: sid, Payload: configureMsg{
		Options: SessionOptions{Mode: "talk", Access: "full", Effort: "high"},
	}}
	// Wait for session_data ack from configureMsg.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-env.evCh:
			if stringField(ev, "type") == "session_data" {
				sessObj, _ := ev["session"].(map[string]any)
				optsObj, _ := sessObj["options"].(map[string]any)
				if stringField(optsObj, "mode") != "agentic" {
					t.Fatalf("configureMsg mutated immutable session mode to %q", stringField(optsObj, "mode"))
				}
				if stringField(optsObj, "access") != "full" {
					t.Fatalf("configureMsg should still update access, got %+v", optsObj)
				}
				goto modeChecked
			}
		case <-deadline:
			t.Fatal("timed out waiting for configureMsg session_data")
		}
	}
modeChecked:

	// 4. Disable dis_addon globally; onSkillsUpdate allows deactivating already-active dis_addon,
	// refuses re-activating it, atomically swaps base skill build -> custom_agentic (pinning prio 1),
	// and refuses activating wrong-mode base skill talk!
	_ = env.sendWSAndWait(t, map[string]any{
		"type": "skill_set_enabled", "requestId": "dis-1", "name": "dis_addon", "enabled": false,
	}, "skill_action_result", "dis-1")

	res.Inbox <- Envelope{SessionID: sid, Payload: skillsUpdateMsg{
		Set: map[string]skills.SessionSkill{
			"dis_addon":      {Active: false}, // deactivating disabled skill: ALLOWED
			"custom_agentic": {Active: true},  // swapping base: deactivates build, pins prio 1
			"talk":           {Active: true},  // wrong mode base: REJECTED
		},
	}}
	deadline = time.After(5 * time.Second)
	for {
		select {
		case ev := <-env.evCh:
			if stringField(ev, "type") != "session_data" {
				continue
			}
			sessObj, _ := ev["session"].(map[string]any)
			sks, _ := sessObj["skills"].(map[string]any)
			ca, _ := sks["custom_agentic"].(map[string]any)
			b, _ := sks["build"].(map[string]any)
			da, _ := sks["dis_addon"].(map[string]any)
			if ca == nil || !boolField(ca, "active") || int(ca["priority"].(float64)) != 1 {
				t.Fatalf("custom_agentic must be active at priority 1: %+v", sks)
			}
			if b != nil && boolField(b, "active") {
				t.Fatalf("build must be atomically deactivated when custom_agentic activates: %+v", sks)
			}
			if _, hasTalk := sks["talk"]; hasTalk {
				t.Fatalf("wrong-mode base skill talk must be rejected: %+v", sks)
			}
			if da != nil && boolField(da, "active") {
				t.Fatalf("deactivating disabled skill dis_addon must succeed: %+v", sks)
			}
			goto swapChecked
		case <-deadline:
			t.Fatal("timed out waiting for skillsUpdateMsg session_data")
		}
	}
swapChecked:

	// Re-activating disabled dis_addon MUST be refused.
	res.Inbox <- Envelope{SessionID: sid, Payload: skillsUpdateMsg{
		Set: map[string]skills.SessionSkill{"dis_addon": {Active: true}},
	}}
	deadline = time.After(5 * time.Second)
	for {
		select {
		case ev := <-env.evCh:
			if stringField(ev, "type") != "session_data" {
				continue
			}
			sessObj, _ := ev["session"].(map[string]any)
			sks, _ := sessObj["skills"].(map[string]any)
			if da, _ := sks["dis_addon"].(map[string]any); da != nil && boolField(da, "active") {
				t.Fatalf("activating disabled skill dis_addon must be refused: %+v", sks)
			}
			goto disRefusedChecked
		case <-deadline:
			t.Fatal("timed out waiting for second skillsUpdateMsg session_data")
		}
	}
disRefusedChecked:

	// 5. use_skill gate and rememberableSkills enforce base skill invariants.
	verdict, _ := useSkillUsableGateWithStore(skillRegistry().all(), nil, "agentic", json.RawMessage(`{"name":"build"}`))
	if verdict != "refuse" {
		t.Fatalf("use_skill gate must refuse base skill build, got %q", verdict)
	}
	rem := rememberableSkills([]SkillChoice{{Name: "build"}, {Name: "plan"}, {Name: "generative_ui_agentic"}})
	baseCount := 0
	for _, c := range rem {
		if sk, ok := skillRegistry().get(c.Name); ok && sk.Base {
			baseCount++
		}
	}
	if baseCount != 1 {
		t.Fatalf("rememberableSkills must clamp to at most 1 base skill, got %+v", rem)
	}

	// 6. Daemon-level sensitive path protection blocks Home-session writes to <slot>/skills/evil.js & <root>/config.json.
	tools.RegisterProtectedDaemonRoot(env.rootDir)
	evilPath := filepath.Join(env.dataDir, "skills", "evil.js")
	cfgPath := filepath.Join(env.rootDir, "config.json")
	brainDir := filepath.Join(env.rootDir, "brain", sid)
	mcpDir := filepath.Join(env.rootDir, "mcp")
	for _, mode := range []string{"auto", "full"} {
		for _, target := range []string{evilPath, cfgPath} {
			ev := tools.EvaluateFSCheckWithReadOnly("fs_write", "write", target, target, mode, env.rootDir, brainDir, false, nil, []string{mcpDir})
			if ev.Verdict != tools.VerdictDeny {
				t.Fatalf("mode=%s daemon sensitive write(%q) = %v, want VerdictDeny", mode, target, ev.Verdict)
			}
		}
		evBrain := tools.EvaluateFSCheckWithReadOnly("fs_write", "write", filepath.Join(brainDir, "ok.txt"), "ok.txt", mode, env.rootDir, brainDir, false, nil, []string{mcpDir})
		if evBrain.Verdict != tools.VerdictAllow {
			t.Fatalf("mode=%s daemon brain write = %v, want VerdictAllow", mode, evBrain.Verdict)
		}
		evMCP := tools.EvaluateFSCheckWithReadOnly("fs_read", "read", filepath.Join(mcpDir, "srv", "tool.json"), "tool.json", mode, env.rootDir, brainDir, false, nil, []string{mcpDir})
		if evMCP.Verdict != tools.VerdictAllow {
			t.Fatalf("mode=%s daemon mcp read = %v, want VerdictAllow", mode, evMCP.Verdict)
		}
	}
}

func TestSkillsAuditRegressionsFindings4To7(t *testing.T) {

	env := newPluginsTestEnv(t)
	defer env.close()

	// Finding #4: skillTemplatesListing must NEVER emit source:"plugin" entries (only builtin & global).
	plDir := filepath.Join(env.rootDir, "plugins", "tmpl-pack")
	if err := os.MkdirAll(filepath.Join(plDir, "skills"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plDir, "plugin.json"), []byte(`{
		"schemaVersion": 1,
		"name": "tmplpack",
		"version": "1.0.0",
		"description": "Plugin with mixin"
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plDir, "skills", "internal_mixin.js"), []byte(`
export default {
  name: "internal_mixin",
  description: "Plugin-only mixin",
  usable: "never",
  body: "internal",
};`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = env.server.sendPluginsCall(pluginsRefreshMsg{Notify: false}, 5*time.Second)

	cfgItem := env.pullConfigItem(t)
	templates, _ := cfgItem["skillTemplates"].([]any)
	for _, rawT := range templates {
		tm, _ := rawT.(map[string]any)
		src := stringField(tm, "source")
		if src != "builtin" && src != "global" {
			t.Fatalf("Finding #4: skillTemplates leaked non-importable source=%q entry: %+v", src, tm)
		}
		if strings.Contains(stringField(tm, "name"), "tmplpack") {
			t.Fatalf("Finding #4: plugin mixin leaked into skillTemplates: %+v", tm)
		}
	}

	// Finding #5: Uppercase/legacy broken files in skillFileErrors can be inspected, renamed/fixed, and deleted.
	skillsDirPath := filepath.Join(env.dataDir, "skills")
	if err := os.MkdirAll(skillsDirPath, 0o700); err != nil {
		t.Fatal(err)
	}
	upperBroken := filepath.Join(skillsDirPath, "MyBrokenSkill.js")
	upperDel := filepath.Join(skillsDirPath, "UpperDelete.js")
	if err := os.WriteFile(upperBroken, []byte(`export default { name: "MyBrokenSkill" };`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upperDel, []byte(`export default { name: "UpperDelete" };`), 0o600); err != nil {
		t.Fatal(err)
	}
	skillRegistry().reload()

	detUpper := env.sendWSAndWait(t, map[string]any{
		"type":      "get_skill_detail",
		"requestId": "det-upper",
		"stem":      "MyBrokenSkill",
	}, "skill_detail", "det-upper")
	uDet, _ := detUpper["detail"].(map[string]any)
	if uDet == nil || stringField(uDet, "stem") != "MyBrokenSkill" || stringField(uDet, "loadError") == "" {
		t.Fatalf("Finding #5: get_skill_detail failed on uppercase broken stem: %+v", detUpper)
	}

	fixUpper := env.sendWSAndWait(t, map[string]any{
		"type":         "skill_upsert",
		"requestId":    "fix-upper",
		"stem":         "my_fixed_skill",
		"previousStem": "MyBrokenSkill",
		"source":       `export default { name: "my_fixed_skill", description: "Fixed from uppercase", usable: "ask", body: "ok" };`,
	}, "skill_action_result", "fix-upper")
	if !boolField(fixUpper, "ok") {
		t.Fatalf("Finding #5: renaming uppercase previousStem failed: %+v", fixUpper)
	}
	if _, err := os.Stat(upperBroken); !os.IsNotExist(err) {
		t.Fatal("Finding #5: MyBrokenSkill.js should have been removed after rename")
	}

	delUpper := env.sendWSAndWait(t, map[string]any{
		"type":      "skill_delete",
		"requestId": "del-upper",
		"stem":      "UpperDelete",
	}, "skill_action_result", "del-upper")
	if !boolField(delUpper, "ok") {
		t.Fatalf("Finding #5: deleting uppercase broken file failed: %+v", delUpper)
	}
	if _, err := os.Stat(upperDel); !os.IsNotExist(err) {
		t.Fatal("Finding #5: UpperDelete.js should have been deleted")
	}

	// Finding #6: Editing a disabled standalone skill into usable:"never" (omitting enabled)
	// must prune its stale DisabledSkills entry and reload before config notify.
	_ = env.sendWSAndWait(t, map[string]any{
		"type":      "skill_set_enabled",
		"requestId": "dis-fix",
		"name":      "my_fixed_skill",
		"enabled":   false,
	}, "skill_action_result", "dis-fix")
	if !env.cfg.load().DisabledSkills["my_fixed_skill"] {
		t.Fatal("expected my_fixed_skill in DisabledSkills")
	}
	toMixin := env.sendWSAndWait(t, map[string]any{
		"type":      "skill_upsert",
		"requestId": "to-mixin",
		"stem":      "my_fixed_skill",
		"source":    `export default { name: "my_fixed_skill", description: "Now a mixin", usable: "never", body: "mixin" };`,
	}, "skill_action_result", "to-mixin")
	if !boolField(toMixin, "ok") {
		t.Fatalf("Finding #6: converting disabled skill to mixin failed: %+v", toMixin)
	}
	if env.cfg.load().DisabledSkills["my_fixed_skill"] {
		t.Fatalf("Finding #6: stale DisabledSkills key survived conversion to usable:never: %+v", env.cfg.load().DisabledSkills)
	}

	// Finding #7: readPluginSkillSourceBounded must check Scope and NOT fall back to unconfined sk.Path when s.plugins != nil.
	outsideFile := filepath.Join(t.TempDir(), "secret_outside.js")
	if err := os.WriteFile(outsideFile, []byte("TOP SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	leaked := env.server.readPluginSkillSourceBounded(skills.Skill{
		PluginDir: "nonexistent-plugin",
		Scope:     "global",
		Path:      outsideFile,
	})
	if leaked != "" {
		t.Fatalf("Finding #7: readPluginSkillSourceBounded fell back to unconfined sk.Path: %q", leaked)
	}
	wrongScope := env.server.readPluginSkillSourceBounded(skills.Skill{
		PluginDir: "tmpl-pack",
		Scope:     "builtin", // actual plugin is "global"
		Path:      filepath.Join(plDir, "skills", "internal_mixin.js"),
	})
	if wrongScope != "" {
		t.Fatalf("Finding #7: readPluginSkillSourceBounded ignored Scope mismatch: %q", wrongScope)
	}

	// #110 Parity: get_skill_detail includes requires / requiresAny / provides (e.g. genui_games & talk).
	detGated := env.sendWSAndWait(t, map[string]any{
		"type":      "get_skill_detail",
		"requestId": "det-gated",
		"name":      "genui_games",
	}, "skill_detail", "det-gated")
	gDet, _ := detGated["detail"].(map[string]any)
	if reqs, _ := gDet["requires"].([]any); len(reqs) != 1 || reqs[0] != "generative_ui_talk" {
		t.Fatalf("#110: get_skill_detail(genui_games) missing requires: %+v", gDet)
	}
	detTalk := env.sendWSAndWait(t, map[string]any{
		"type":      "get_skill_detail",
		"requestId": "det-talk-prov",
		"name":      "talk",
	}, "skill_detail", "det-talk-prov")
	tDet, _ := detTalk["detail"].(map[string]any)
	if prov, _ := tDet["provides"].([]any); len(prov) == 0 {
		t.Fatalf("#110: get_skill_detail(talk) missing provides: %+v", tDet)
	}

	// #110 Parity: get_plugin_detail sets canDisable=false on workspace plugin skills.
	wsDir := t.TempDir()
	wsPl := filepath.Join(wsDir, ".indirect", "plugins", "ws-ro")
	if err := os.MkdirAll(filepath.Join(wsPl, "skills"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsPl, "plugin.json"), []byte(`{"schemaVersion":1,"name":"wsro","version":"1.0.0","description":"ws"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsPl, "skills", "addon.js"), []byte(`export default { name: "addon", description: "ws addon", usable: "yolo", body: "ok" };`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = env.sendWSAndWait(t, map[string]any{
		"type": "set_workspace_trust", "requestId": "trust-wsro", "path": wsDir, "trusted": true,
	}, "workspace_trust_updated", "trust-wsro")
	wsDetEv := env.sendWSAndWait(t, map[string]any{
		"type": "get_plugin_detail", "requestId": "det-wsro", "dir": "ws-ro", "scope": "workspace", "workspacePath": wsDir,
	}, "plugin_detail", "det-wsro")
	wsDetObj, _ := wsDetEv["detail"].(map[string]any)
	wsSkList, _ := wsDetObj["skills"].([]any)
	if len(wsSkList) != 1 {
		t.Fatalf("#110: expected 1 workspace plugin skill detail, got %+v", wsSkList)
	}
	if wsSk0, _ := wsSkList[0].(map[string]any); boolField(wsSk0, "canDisable") {
		t.Fatalf("#110: workspace plugin skill must set canDisable=false: %+v", wsSk0)
	}
}

func TestCreateSessionModeAndCwdInference(t *testing.T) {

	env := newPluginsTestEnv(t)
	defer env.close()

	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Fatalf("UserHomeDir: %v", err)
	}
	homeAbs, err := filepath.Abs(home)
	if err != nil {
		t.Fatalf("filepath.Abs(home): %v", err)
	}

	// 1. Explicit mode: "talk" + workspace cwd -> mode stays "talk", cwd forced to Home.
	ws1 := t.TempDir()
	ev1 := env.sendWSAndWait(t, map[string]any{
		"type":      "create_session",
		"requestId": "mode-inf-1",
		"cwd":       ws1,
		"options":   map[string]any{"mode": "talk"},
	}, "session_created", "mode-inf-1")
	s1, _ := ev1["session"].(map[string]any)
	opts1, _ := s1["options"].(map[string]any)
	if got := stringField(opts1, "mode"); got != "talk" {
		t.Fatalf("case 1: mode = %q, want talk", got)
	}
	if got := stringField(s1, "cwd"); !pathSamePlatform(got, homeAbs) {
		t.Fatalf("case 1: cwd = %q, want Home %q", got, homeAbs)
	}

	// 2. Omitted mode + talk base skill + workspace cwd -> inferred "talk", cwd forced to Home.
	ws2 := t.TempDir()
	ev2 := env.sendWSAndWait(t, map[string]any{
		"type":      "create_session",
		"requestId": "mode-inf-2",
		"cwd":       ws2,
		"options": map[string]any{
			"skills": []map[string]any{{"name": "talk"}},
		},
	}, "session_created", "mode-inf-2")
	s2, _ := ev2["session"].(map[string]any)
	opts2, _ := s2["options"].(map[string]any)
	if got := stringField(opts2, "mode"); got != "talk" {
		t.Fatalf("case 2: mode = %q, want talk", got)
	}
	if got := stringField(s2, "cwd"); !pathSamePlatform(got, homeAbs) {
		t.Fatalf("case 2: cwd = %q, want Home %q", got, homeAbs)
	}

	// 3. Omitted mode + empty or "~" cwd -> defaults to "talk" + Home.
	for i, rawCwd := range []string{"", "~", homeAbs} {
		reqID := "mode-inf-3-" + string(rune('a'+i))
		ev3 := env.sendWSAndWait(t, map[string]any{
			"type":      "create_session",
			"requestId": reqID,
			"cwd":       rawCwd,
		}, "session_created", reqID)
		s3, _ := ev3["session"].(map[string]any)
		opts3, _ := s3["options"].(map[string]any)
		if got := stringField(opts3, "mode"); got != "talk" {
			t.Fatalf("case 3 (%q): mode = %q, want talk", rawCwd, got)
		}
		if got := stringField(s3, "cwd"); !pathSamePlatform(got, homeAbs) {
			t.Fatalf("case 3 (%q): cwd = %q, want Home %q", rawCwd, got, homeAbs)
		}
	}

	// 4. Omitted mode + explicit non-Home cwd -> inferred "agentic", preserves cwd.
	ws4 := t.TempDir()
	ws4Abs, _ := filepath.Abs(ws4)
	ev4 := env.sendWSAndWait(t, map[string]any{
		"type":      "create_session",
		"requestId": "mode-inf-4",
		"cwd":       ws4,
	}, "session_created", "mode-inf-4")
	s4, _ := ev4["session"].(map[string]any)
	opts4, _ := s4["options"].(map[string]any)
	if got := stringField(opts4, "mode"); got != "agentic" {
		t.Fatalf("case 4: mode = %q, want agentic", got)
	}
	if got := stringField(s4, "cwd"); !pathSamePlatform(got, ws4Abs) {
		t.Fatalf("case 4: cwd = %q, want %q", got, ws4Abs)
	}
}
