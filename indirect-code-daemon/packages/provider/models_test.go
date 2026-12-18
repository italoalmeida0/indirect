package provider

import (
	"encoding/json"
	"testing"
)

func TestModelSupportsVision(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		modalities    []string
		wantKnown     bool
		wantSupported bool
	}{
		{
			name:          "nil_modalities_unknown_allows_attempt",
			modalities:    nil,
			wantKnown:     false,
			wantSupported: true,
		},
		{
			name:          "empty_modalities_unknown_allows_attempt",
			modalities:    []string{},
			wantKnown:     false,
			wantSupported: true,
		},
		{
			name:          "blank_only_modalities_treated_as_unknown",
			modalities:    []string{"", "   "},
			wantKnown:     false,
			wantSupported: true,
		},
		{
			name:          "text_and_image_supported",
			modalities:    []string{"text", "image"},
			wantKnown:     true,
			wantSupported: true,
		},
		{
			name:          "case_insensitive_image_supported",
			modalities:    []string{"TEXT", " Image "},
			wantKnown:     true,
			wantSupported: true,
		},
		{
			name:          "explicit_text_only_not_supported",
			modalities:    []string{"text"},
			wantKnown:     true,
			wantSupported: false,
		},
		{
			name:          "explicit_text_and_audio_without_image_not_supported",
			modalities:    []string{"text", "audio"},
			wantKnown:     true,
			wantSupported: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := Model{ID: "test-model", InputModalities: tc.modalities}
			known, supported := m.SupportsVision()
			if known != tc.wantKnown || supported != tc.wantSupported {
				t.Fatalf("SupportsVision(%v) = (%v, %v), want (%v, %v)",
					tc.modalities, known, supported, tc.wantKnown, tc.wantSupported)
			}
		})
	}
}

func TestModelInputModalitiesJSONRoundTrip(t *testing.T) {
	t.Parallel()
	raw := `{"provider":"anthropic","id":"claude-sonnet","input_modalities":["text","image"]}`
	var m Model
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if known, sup := m.SupportsVision(); !known || !sup {
		t.Fatalf("expected vision supported after unmarshal, got (%v, %v)", known, sup)
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var round Model
	if err := json.Unmarshal(out, &round); err != nil {
		t.Fatalf("re-unmarshal: %v", err)
	}
	if len(round.InputModalities) != 2 || round.InputModalities[0] != "text" || round.InputModalities[1] != "image" {
		t.Fatalf("unexpected round-trip modalities: %+v", round.InputModalities)
	}
}
