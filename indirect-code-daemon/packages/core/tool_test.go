package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type registryProbeTool struct{ name string }

func (t registryProbeTool) Name() string            { return t.name }
func (t registryProbeTool) Description() string     { return "probe" }
func (t registryProbeTool) Schema() json.RawMessage { return json.RawMessage(`{}`) }
func (t registryProbeTool) Execute(ctx context.Context, args json.RawMessage, progress func(string)) (ToolResult, error) {
	return ToolResult{}, nil
}

func TestRegistryGetUnknownToolListsAlternatives(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(
		registryProbeTool{name: "search"},
		registryProbeTool{name: "glob"},
		registryProbeTool{name: "read"},
	)
	_, err := reg.Get("grep")
	if err == nil {
		t.Fatal("Get(grep) should fail")
	}
	msg := err.Error()
	if !strings.Contains(msg, `unknown tool "grep"`) {
		t.Fatalf("error should name the unknown tool: %q", msg)
	}
	if !strings.Contains(msg, `"search"`) {
		t.Fatalf("error should suggest the closest tool: %q", msg)
	}
	for _, name := range []string{"glob", "read", "search"} {
		if !strings.Contains(msg, name) {
			t.Fatalf("error should list available tool %q: %q", name, msg)
		}
	}
}

func TestRegistryGetUnknownToolWithoutNearMatchStillLists(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(registryProbeTool{name: "read"})
	_, err := reg.Get("mark_task_complete_placeholder")
	if err == nil {
		t.Fatal("Get should fail for an unknown name")
	}
	msg := err.Error()
	if !strings.Contains(msg, "Available tools: read") {
		t.Fatalf("error should list the registry contents: %q", msg)
	}
}

func TestRegistryGetPatchSuggestsEdit(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(registryProbeTool{name: "edit"})
	_, err := reg.Get("patch")
	if err == nil {
		t.Fatal("legacy patch name should not resolve directly")
	}
	if !strings.Contains(err.Error(), `did you mean "edit"?`) {
		t.Fatalf("expected hint for edit, got: %v", err)
	}
}

func TestRegistryGetLegacyWebSearchAliasesSuggestWebSearch(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(registryProbeTool{name: "web_search"})
	for _, alias := range []string{"search_web", "websearch", "google_search", "internet_search"} {
		_, err := reg.Get(alias)
		if err == nil {
			t.Fatalf("alias %q should not resolve directly", alias)
		}
		if !strings.Contains(err.Error(), `did you mean "web_search"?`) {
			t.Fatalf("alias %q expected hint for web_search, got: %v", alias, err)
		}
	}
}
