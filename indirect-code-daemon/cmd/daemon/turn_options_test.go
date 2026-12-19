package main

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestBrainAndSwarmScratchInstructionsDocumentEnvVars(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	brainDir := filepath.Join(root, ".indirect-code", "brain", "sess_test_123")
	scratchDir := filepath.Join(root, ".indirect-code", "swarms", "swarm_0123456789abcdef792f4", "scratch")

	// Talk mode or empty path must emit nothing.
	if got := brainInstructions("talk", brainDir); got != "" {
		t.Fatalf("brainInstructions(talk) = %q, want empty", got)
	}
	if got := brainInstructions("agentic", ""); got != "" {
		t.Fatalf("brainInstructions(empty) = %q, want empty", got)
	}
	if got := swarmScratchInstructions("talk", scratchDir); got != "" {
		t.Fatalf("swarmScratchInstructions(talk) = %q, want empty", got)
	}
	if got := swarmScratchInstructions("agentic", ""); got != "" {
		t.Fatalf("swarmScratchInstructions(empty) = %q, want empty", got)
	}

	brain := brainInstructions("agentic", brainDir)
	for _, want := range []string{
		"### Session workspace (private)",
		brainDir,
		"BRAIN_DIR",
		`"$BRAIN_DIR"`,
		"process.env.BRAIN_DIR",
		"bash",
		"run_code",
	} {
		if !strings.Contains(brain, want) {
			t.Errorf("brainInstructions missing %q:\n%s", want, brain)
		}
	}
	if strings.Contains(brain, "NEVER use shell or terminal commands") {
		t.Errorf("brainInstructions contains forbidden shell prohibition:\n%s", brain)
	}
	if runtime.GOOS == "windows" {
		if slash := filepath.ToSlash(brainDir); !strings.Contains(brain, slash) {
			t.Errorf("brainInstructions missing Windows forward-slash path %q:\n%s", slash, brain)
		}
	}

	scratch := swarmScratchInstructions("agentic", scratchDir)
	for _, want := range []string{
		"### Shared Swarm scratch workspace",
		scratchDir,
		"SWARM_SCRATCH",
		`"$SWARM_SCRATCH"`,
		"process.env.SWARM_SCRATCH",
		"native `read`",
		"headless",
	} {
		if !strings.Contains(scratch, want) {
			t.Errorf("swarmScratchInstructions missing %q:\n%s", want, scratch)
		}
	}
	if runtime.GOOS == "windows" {
		if slash := filepath.ToSlash(scratchDir); !strings.Contains(scratch, slash) {
			t.Errorf("swarmScratchInstructions missing Windows forward-slash path %q:\n%s", slash, scratch)
		}
	}

	// Verify systemPromptWithCustomizationsAndScratch wires both in agentic mode and omits both in talk mode.
	agenticSys := systemPromptWithCustomizationsAndScratch(
		DaemonConfig{},
		root,
		SessionOptions{Mode: "agentic", Access: "auto"},
		brainDir,
		scratchDir,
		"",
		nil,
		"",
	)
	if !strings.Contains(agenticSys, `"$BRAIN_DIR"`) || !strings.Contains(agenticSys, `"$SWARM_SCRATCH"`) {
		t.Fatalf("agentic system prompt missing BRAIN_DIR / SWARM_SCRATCH docs:\n%s", agenticSys)
	}

	talkSys := systemPromptWithCustomizationsAndScratch(
		DaemonConfig{},
		root,
		SessionOptions{Mode: "talk", Access: "auto"},
		brainDir,
		scratchDir,
		"",
		nil,
		"",
	)
	if strings.Contains(talkSys, "BRAIN_DIR") || strings.Contains(talkSys, "SWARM_SCRATCH") {
		t.Fatalf("talk system prompt must NOT include brain or swarm scratch sections:\n%s", talkSys)
	}
}

func TestLocalFileLinksDirectiveInSystemPrompt(t *testing.T) {
	t.Parallel()
	agenticStatic := SystemStatic("agentic")
	if !strings.Contains(agenticStatic, inlineImagesDirective) {
		t.Fatalf("SystemStatic(agentic) missing inlineImagesDirective:\n%s", agenticStatic)
	}
	if !strings.Contains(agenticStatic, localFileLinksDirective) {
		t.Fatalf("SystemStatic(agentic) missing localFileLinksDirective:\n%s", agenticStatic)
	}
	for _, want := range []string{
		"Local file links:",
		"[filename](path/to/file.ext)",
		"[filename](path/to/file.ext#L10-L25)",
		"$BRAIN_DIR",
		"$SWARM_SCRATCH",
		"pdf_cache",
	} {
		if !strings.Contains(agenticStatic, want) {
			t.Fatalf("SystemStatic(agentic) missing %q:\n%s", want, agenticStatic)
		}
	}

	agenticPrompt := sessionSystemPrompt(DaemonConfig{}, t.TempDir(), SessionOptions{Mode: "agentic", Access: "auto"})
	if !strings.Contains(agenticPrompt, localFileLinksDirective) {
		t.Fatalf("sessionSystemPrompt(agentic) missing localFileLinksDirective:\n%s", agenticPrompt)
	}

	talkStatic := SystemStatic("talk")
	if strings.Contains(talkStatic, "Local file links:") || strings.Contains(talkStatic, "Inline images:") {
		t.Fatalf("SystemStatic(talk) must NOT include local file links or inline images directives:\n%s", talkStatic)
	}
}
