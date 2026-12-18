package provider

import (
	"slices"
	"testing"
)

func TestAvailableReasoningLevels(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		model Model
		want  []string
	}{
		{name: "unsupported", model: Model{}, want: []string{""}},
		{name: "generic", model: Model{Reasoning: true}, want: []string{"", "low", "medium", "high"}},
		{
			name: "per-model overrides",
			model: Model{
				Reasoning:         true,
				ReasoningLevelMap: map[string]string{"minimum": "low", "high": "", "max": "max"},
			},
			want: []string{"", "low", "medium", "max"},
		},
		{
			name: "explicit levels extend generic defaults",
			model: Model{
				Reasoning: true,
				ReasoningLevelMap: map[string]string{
					"minimum": "", "low": "", "medium": "", "high": "high", "xhigh": "xhigh", "max": "max",
				},
			},
			want: []string{"", "high", "xhigh", "max"},
		},
		{
			name: "explicit catalog without medium (deepseek-flash)",
			model: Model{
				Reasoning: true,
				ReasoningLevelMap: map[string]string{
					"low": "low", "high": "high", "xhigh": "xhigh", "max": "max",
				},
			},
			want: []string{"", "low", "high", "xhigh", "max"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := AvailableReasoningLevels(tt.model); !slices.Equal(got, tt.want) {
				t.Fatalf("levels = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestClampReasoningForModel(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		model Model
		level string
		want  string
	}{
		{name: "unsupported", model: Model{}, level: "high", want: ""},
		{name: "generic max", model: Model{Reasoning: true}, level: "max", want: "high"},
		{
			name:  "explicit equivalent",
			model: Model{Reasoning: true, ReasoningLevelMap: map[string]string{"minimum": "high"}},
			level: "minimum",
			want:  "high",
		},
		{
			name:  "explicit max extends generic defaults",
			model: Model{Reasoning: true, ReasoningLevelMap: map[string]string{"max": "max"}},
			level: "max",
			want:  "max",
		},
		{
			name: "medium clamps cleanly to high when model advertises low/high/xhigh/max",
			model: Model{
				Reasoning: true,
				ReasoningLevelMap: map[string]string{
					"low": "low", "high": "high", "xhigh": "xhigh", "max": "max",
				},
			},
			level: "medium",
			want:  "high",
		},
		{
			name: "explicit off stays off on catalog model",
			model: Model{
				Reasoning: true,
				ReasoningLevelMap: map[string]string{
					"low": "low", "high": "high", "xhigh": "xhigh", "max": "max",
				},
			},
			level: "none",
			want:  "",
		},
		{
			name: "minimum clamps to low when model advertises low/high/xhigh/max",
			model: Model{
				Reasoning: true,
				ReasoningLevelMap: map[string]string{
					"low": "low", "high": "high", "xhigh": "xhigh", "max": "max",
				},
			},
			level: "minimum",
			want:  "low",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ClampReasoningForModel(tt.model, tt.level); got != tt.want {
				t.Fatalf("level = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReasoningEffortMappings(t *testing.T) {
	t.Parallel()
	cases := []struct {
		level      string
		budget     int
		normalized string
	}{
		{"", 0, ""},
		{"off", 0, ""},
		{"none", 0, ""},
		{"min", 1024, "minimum"},
		{"minimum", 1024, "minimum"},
		{"low", 2048, "low"},
		{"med", 8192, "medium"},
		{"medium", 8192, "medium"},
		{"hi", 16384, "high"},
		{"high", 16384, "high"},
		{"xhigh", 32768, "xhigh"},
		{"maximum", 32768, "xhigh"},
		{"max", 32768, "max"},
	}

	for _, tc := range cases {
		t.Run(tc.level, func(t *testing.T) {
			if got := NormalizeReasoning(tc.level); got != tc.normalized {
				t.Errorf("NormalizeReasoning(%q) = %q; want %q", tc.level, got, tc.normalized)
			}
			if got := ReasoningBudget(tc.level); got != tc.budget {
				t.Errorf("ReasoningBudget(%q) = %d; want %d", tc.level, got, tc.budget)
			}
		})
	}
}
