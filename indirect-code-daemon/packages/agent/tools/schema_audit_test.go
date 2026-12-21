package tools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// Schema audit: every tool's json.RawMessage schema must be valid JSON, be
// an object schema, and have `required` keys that actually exist in
// `properties`. This pins the class of bug where a raw-string literal
// silently goes invalid (a Go raw string cannot contain backticks, and a
// broken schema only surfaces at the provider API). Schema() never touches
// the sandbox/hosts, so nil is fine for the tools that carry one.
func TestToolSchemasAreValidJSON(t *testing.T) {
	t.Parallel()
	tools := []interface{ Schema() json.RawMessage }{
		&BashTool{},
		&ReadTool{},
		&WriteTool{},
		&EditTool{},
		&GlobTool{},
		&SearchTool{},
		&InspectTool{},
		&WebSearchTool{},
		&FetchURLTool{},
		&ExecScriptTool{},
		&FinishEntireRequestTool{},
		&CheckpointTool{},
		&MessageUserTool{},
		&TodoTool{},
		&QuestionTool{},
		&BgCancelTool{},
		&BgAwaitTool{},
		&BgCheckTool{},
		&WidgetSetTool{},
		&WidgetListTool{},
		&WidgetLintTool{},
		&WidgetReadTool{},
		&WidgetEditTool{},
		&SessionHistoryTool{},
		&ExploreTool{},
		&InspectImagesTool{},
		&InvokeSubagentTool{},
		&SendMessageTool{},
		&AwaitSubagentsTool{},
		&ManageSubagentsTool{},
		&SwarmTool{},
		&PostMessageTool{},
		&ReadBoardTool{},
		&SwarmWaitTool{},
		&SwarmPlanTool{},
		&GoalTool{},
		NewAppStageTool(nil),
		NewAppManifestSetTool(nil),
		NewAppBackendTestTool(nil),
		NewAppFrontendLintTool(nil),
		NewAppDeployTool(nil),
		NewAppServerLogsTool(nil),
	}
	for _, tool := range tools {
		raw := tool.Schema()
		if !json.Valid(raw) {
			t.Fatalf("%T schema is not valid JSON: %s", tool, raw)
		}
		var shape struct {
			Type       string                     `json:"type"`
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if err := json.Unmarshal(raw, &shape); err != nil {
			t.Fatalf("%T schema does not unmarshal: %v", tool, err)
		}
		if shape.Type != "" && shape.Type != "object" {
			t.Fatalf("%T schema type %q: tools take one JSON object", tool, shape.Type)
		}
		for _, req := range shape.Required {
			if _, ok := shape.Properties[req]; !ok {
				t.Fatalf("%T schema requires %q but does not declare it in properties", tool, req)
			}
		}
		for name := range shape.Properties {
			if name == "" {
				t.Fatalf("%T schema has an empty property name", tool)
			}
		}
	}
}

// The widget_set schema has two variants (talk omits src_file); both must
// declare the shared keys and stay valid — a raw-string edit can break one
// branch without touching the other.
func TestWidgetSetSchemaVariants(t *testing.T) {
	t.Parallel()
	for _, allow := range []bool{true, false} {
		raw := (&WidgetSetTool{AllowSrcFile: allow}).Schema()
		if !json.Valid(raw) {
			t.Fatalf("AllowSrcFile=%v schema invalid: %s", allow, raw)
		}
		var shape struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if err := json.Unmarshal(raw, &shape); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"id", "content", "state", "delete"} {
			if _, ok := shape.Properties[key]; !ok {
				t.Fatalf("AllowSrcFile=%v schema missing %q", allow, key)
			}
		}
		if _, ok := shape.Properties["src_file"]; ok != allow {
			t.Fatalf("AllowSrcFile=%v schema src_file presence = %v", allow, ok)
		}
		for _, req := range shape.Required {
			if _, ok := shape.Properties[req]; !ok {
				t.Fatalf("AllowSrcFile=%v requires undeclared %q", allow, req)
			}
		}
	}
}

// bash, exec_script and bg_await all declare a unified `summary` property;
// bash and exec_script keep `summary` optional (auto-deriving from command/code),
// while bg_await requires it.
func TestExecutionAndAwaitToolsRequireSummary(t *testing.T) {
	t.Parallel()

	for _, tool := range []interface {
		Name() string
		Schema() json.RawMessage
	}{
		&BashTool{},
		&ExecScriptTool{},
		&BgAwaitTool{},
	} {
		var shape struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
			Required []string `json:"required"`
		}
		if err := json.Unmarshal(tool.Schema(), &shape); err != nil {
			t.Fatalf("%s schema unmarshal: %v", tool.Name(), err)
		}
		prop, ok := shape.Properties["summary"]
		if !ok || strings.TrimSpace(prop.Description) == "" {
			t.Fatalf("%s must declare summary with description", tool.Name())
		}
		if tool.Name() == "bg_await" {
			if !slices.Contains(shape.Required, "summary") {
				t.Fatalf("bg_await must require summary, got required=%v", shape.Required)
			}
			if _, hasReason := shape.Properties["reason"]; hasReason {
				t.Fatalf("bg_await schema must expose summary, not reason")
			}
		} else if slices.Contains(shape.Required, "summary") {
			t.Fatalf("%s must keep summary optional (auto-derived when omitted), got required=%v", tool.Name(), shape.Required)
		}
	}

	// BgAwaitTool still requires a non-empty summary.
	bg := &BgAwaitTool{}
	for _, raw := range []string{
		`{"max_wait_seconds":5,"waiting_for":"bg_1"}`,
		`{"max_wait_seconds":5,"waiting_for":"bg_1","summary":"   \n\t  "}`,
	} {
		if _, err := bg.Execute(context.Background(), json.RawMessage(raw), nil); err == nil {
			t.Fatalf("bg_await args %s must fail without non-empty summary", raw)
		}
	}
}
