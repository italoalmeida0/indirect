package migrations

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"indirect/indirect-code-daemon/packages/skills"
)

func TestMigrateV7IconOvenSkills(t *testing.T) {
	t.Parallel()
	slotDir := t.TempDir()

	// Stamp v6 so Migrate runs only v7.
	if err := os.WriteFile(filepath.Join(slotDir, "storage_version.json"), []byte(`{"version": 6}`), 0o600); err != nil {
		t.Fatal(err)
	}
	skillsDir := filepath.Join(slotDir, "skills")
	if err := os.MkdirAll(skillsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Verbatim exact match + semantic renames + quotes + mixed case + unknown fallback + mdi preservation.
	files := map[string]string{
		"exact.js": `export default {
  name: "exact_skill",
  description: "Uses exact lucide match",
  icon: "lucide:hammer",
  body: "Do work.",
};
`,
		"renamed.js": `export default {
  name: "renamed_skill",
  description: "Uses non-exact lucide name",
  icon: 'lucide:messages-square',
  body: "Chat nicely.",
};
`,
		"mixed_case.js": "export default {\n  name: \"mixed_skill\",\n  description: \"Mixed case & backticks\",\n  icon: `LUCIDE:Shield-Check`,\n  body: \"Verify.\",\n};\n",
		"fallback.js": `export default {
  name: "fallback_skill",
  description: "Unknown lucide name falls back cleanly",
  icon: "lucide:totally-made-up-icon-999",
  body: "Fallback.",
};
`,
		"bare_renamed.js": `export default {
  name: "bare_renamed",
  description: "Bare renamed lucide icon",
  icon: "blocks",
  body: "Blocks.",
};
`,
		"bare_exact.js": `export default {
  name: "bare_exact",
  description: "Bare exact icon stays bare",
  icon: "rocket",
  body: "Rocket.",
};
`,
		"mdi_kept.js": `export default {
  name: "mdi_skill",
  description: "MDI icon must stay untouched",
  icon: "mdi:language-javascript",
  body: "Run JS.",
};
`,
		"genui_prose.js": `export default {
  name: "genui_prose",
  description: "Mentions lucide-react in prose",
  icon: "lucide:zap",
  body: "Never static-import lucide-react in widgets.",
};
`,
		"notes.md": `This non-JS file mentions "lucide:hammer" and must stay untouched.`,
	}

	for name, content := range files {
		if err := os.WriteFile(filepath.Join(skillsDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	applied, err := Migrate(slotDir)
	if err != nil {
		t.Fatalf("Migrate v6->v7 failed: %v", err)
	}
	if len(applied) != CurrentVersion-6 || applied[0] != 7 || applied[len(applied)-1] != CurrentVersion {
		t.Fatalf("applied = %v, want chain 7..%d", applied, CurrentVersion)
	}
	if v, err := StoredVersion(slotDir); err != nil || v != CurrentVersion {
		t.Fatalf("StoredVersion = %d (err=%v), want %d", v, err, CurrentVersion)
	}

	wantIcons := map[string]string{
		"exact.js":        "iconoven:hammer",
		"renamed.js":      "iconoven:messages",
		"mixed_case.js":   "iconoven:shield-check",
		"fallback.js":     "iconoven:sparkles",
		"bare_renamed.js": "iconoven:building-blocks",
		"bare_exact.js":   "iconoven:rocket",
		"mdi_kept.js":     "mdi:language-javascript",
		"genui_prose.js":  "iconoven:inference-bolt",
	}

	// Every migrated .js skill must parse cleanly through packages/skills!
	for name, wantIcon := range wantIcons {
		raw, err := os.ReadFile(filepath.Join(skillsDir, name))
		if err != nil {
			t.Fatal(err)
		}
		sk, err := skills.Parse(name, raw)
		if err != nil {
			t.Fatalf("skills.Parse(%s) failed after v7 migration: %v\nsource:\n%s", name, err, string(raw))
		}
		if sk.Icon != wantIcon {
			t.Fatalf("%s: parsed icon = %q, want %q\nsource:\n%s", name, sk.Icon, wantIcon, string(raw))
		}
	}

	// Prose mentioning "lucide-react" must be preserved verbatim.
	proseRaw, _ := os.ReadFile(filepath.Join(skillsDir, "genui_prose.js"))
	if !strings.Contains(string(proseRaw), "lucide-react") {
		t.Fatalf("lucide-react prose should not be altered:\n%s", string(proseRaw))
	}

	// Non-JS files must not be touched.
	mdRaw, _ := os.ReadFile(filepath.Join(skillsDir, "notes.md"))
	if string(mdRaw) != files["notes.md"] {
		t.Fatalf("non-JS file was modified: %q", string(mdRaw))
	}

	// Idempotency: re-running applyV7 + verifyV7 changes nothing.
	snapshots := map[string]string{}
	for name := range wantIcons {
		b, _ := os.ReadFile(filepath.Join(skillsDir, name))
		snapshots[name] = string(b)
	}
	if err := applyV7(slotDir); err != nil {
		t.Fatalf("idempotent applyV7 failed: %v", err)
	}
	if err := verifyV7(slotDir); err != nil {
		t.Fatalf("verifyV7 failed: %v", err)
	}
	for name, before := range snapshots {
		after, _ := os.ReadFile(filepath.Join(skillsDir, name))
		if string(after) != before {
			t.Fatalf("idempotent re-run modified %s", name)
		}
	}

	// Re-running Migrate returns empty applied slice.
	applied2, err := Migrate(slotDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied2) != 0 {
		t.Fatalf("second Migrate applied = %v, want empty", applied2)
	}
}

func TestVerifyV7RejectsSurvivingLucideIcon(t *testing.T) {
	t.Parallel()
	slotDir := t.TempDir()
	skillsDir := filepath.Join(slotDir, "skills")
	if err := os.MkdirAll(skillsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillsDir, "broken.js"), []byte(`export default { name: "x", description: "d", icon: "lucide:hammer", body: "b" };`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyV7(slotDir); err == nil {
		t.Fatal("verifyV7 must fail when a legacy lucide: icon survives")
	}
}

func TestMigrateV7PreservesBodyProseCommentsWhitespaceCaseAndSkipsSymlinks(t *testing.T) {
	t.Parallel()
	slotDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(slotDir, "storage_version.json"), []byte(`{"version": 6}`), 0o600); err != nil {
		t.Fatal(err)
	}
	skillsDir := filepath.Join(slotDir, "skills")
	if err := os.MkdirAll(skillsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Prose inside `body:` and comments mentioning `icon: "box"` or `"lucide:hammer"` MUST NOT be rewritten!
	proseBodySkill := "// Example comment mentioning \"lucide:hammer\" and icon: \"box\"\nexport default {\n  name: \"prose_safe\",\n  description: \"Mentions lucide:hammer in description\",\n  icon: \" lucide:square \",\n  body: `Use { icon: \"box\", fallback: \"lucide:hammer\" } in your example docs.`,\n};\n"
	if err := os.WriteFile(filepath.Join(skillsDir, "prose_safe.js"), []byte(proseBodySkill), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Whitespace-padded bare renamed icon + uppercase `.JS` filename.
	upperSkill := `export default {
  name: "upper_skill",
  description: "Uppercase .JS with padded bare icon",
  icon: " circle ",
  body: "Works.",
};
`
	if err := os.WriteFile(filepath.Join(skillsDir, "UpperSkill.JS"), []byte(upperSkill), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Broken symlink named `dangling.js` must not abort migration or verification.
	_ = os.Symlink(filepath.Join(slotDir, "does-not-exist.js"), filepath.Join(skillsDir, "dangling.js"))

	applied, err := Migrate(slotDir)
	if err != nil {
		t.Fatalf("Migrate v6->v7 failed: %v", err)
	}
	if len(applied) != CurrentVersion-6 || applied[0] != 7 || applied[len(applied)-1] != CurrentVersion {
		t.Fatalf("applied = %v, want chain 7..%d", applied, CurrentVersion)
	}

	rawProse, err := os.ReadFile(filepath.Join(skillsDir, "prose_safe.js"))
	if err != nil {
		t.Fatal(err)
	}
	sProse := string(rawProse)
	if !strings.Contains(sProse, `// Example comment mentioning "lucide:hammer" and icon: "box"`) {
		t.Fatalf("comment was altered:\n%s", sProse)
	}
	if !strings.Contains(sProse, `{ icon: "box", fallback: "lucide:hammer" }`) {
		t.Fatalf("body prose was altered:\n%s", sProse)
	}
	skProse, err := skills.Parse("prose_safe.js", rawProse)
	if err != nil {
		t.Fatalf("skills.Parse(prose_safe.js) failed: %v\n%s", err, sProse)
	}
	if skProse.Icon != "iconoven:stop" {
		t.Fatalf("prose_safe icon = %q, want iconoven:stop", skProse.Icon)
	}

	rawUpper, err := os.ReadFile(filepath.Join(skillsDir, "UpperSkill.JS"))
	if err != nil {
		t.Fatal(err)
	}
	skUpper, err := skills.Parse("UpperSkill.JS", rawUpper)
	if err != nil {
		t.Fatalf("skills.Parse(UpperSkill.JS) failed: %v\n%s", err, string(rawUpper))
	}
	if skUpper.Icon != "iconoven:bullet-sign" {
		t.Fatalf("UpperSkill.JS icon = %q, want iconoven:bullet-sign", skUpper.Icon)
	}

	// 4. Truncated/malformed template & string escapes must never panic.
	for _, malformed := range []string{
		"`${\"\\",
		"`${'\\",
		"`${\\",
		"\"\\",
		"/* unterminated",
	} {
		got, hasLegacy := scanV7SkillSource(malformed)
		if got != malformed || hasLegacy {
			t.Fatalf("scanV7SkillSource(%q) = (%q, %v), want unchanged with hasLegacy=false", malformed, got, hasLegacy)
		}
	}
}
