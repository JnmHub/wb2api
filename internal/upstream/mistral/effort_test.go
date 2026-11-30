package mistral

import (
	"testing"

	"wb2api/internal/jsonx"
)

// The ladders below are the ones the live upstream advertises (2026-11-29).
// A clamp that disagrees with them is a 400 at request time.
func TestClampEffortRespectsTheAdvertisedLadder(t *testing.T) {
	cases := []struct {
		model, want, expect string
		known               bool
	}{
		// A level the model accepts is forwarded unchanged.
		{"zai-glm-5-3", "low", "low", true},
		{"zai-glm-5-3", "low", "low", true},
		{"zai-glm-5-3", "max", "max", true},
		// "medium" is not in GLM's ladder: it must never reach the wire.
		{"zai-glm-5-3", "medium", "low", true},
		{"deepseek-v4-1-flash-1017", "medium", "low", true},
		{"deepseek-v4-1-flash-1017", "none", "none", true},
		// Mistral Large 4 is the one id where medium exists; max does not.
		{"mistral-large-4", "medium", "medium", true},
		{"mistral-large-4", "max", "high", true},
		// A Vibe id accepts only high|none: low must round UP, not down.
		{"mistral-vibe-cli-latest", "low", "high", true},
		{"mistral-vibe-cli-latest", "medium", "high", true},
		{"mistral-vibe-cli-latest", "none", "none", true},
		{"mistral-small-latest", "low", "high", true},
		// Codestral has no knob at all.
		{"codestral-latest", "high", "", false},
	}
	for _, c := range cases {
		got, known := ClampEffort(c.model, c.want)
		if known != c.known || got != c.expect {
			t.Fatalf("ClampEffort(%q, %q) = %q,%v; want %q,%v", c.model, c.want, got, known, c.expect, c.known)
		}
	}
}

func TestDefaultEffortOnlyPicksAcceptedLevels(t *testing.T) {
	if level, ok := DefaultEffort("zai-glm-5-3"); !ok || level != "low" {
		t.Fatalf("glm default = %q %v, want low", level, ok)
	}
	if level, ok := DefaultEffort("mistral-large-4"); !ok || level != "medium" {
		t.Fatalf("large default = %q %v, want medium", level, ok)
	}
	if level, ok := DefaultEffort("mistral-vibe-cli-latest"); !ok || level != "high" {
		t.Fatalf("vibe default = %q %v, want high", level, ok)
	}
	if _, ok := DefaultEffort("codestral-latest"); ok {
		t.Fatal("a model without a knob must not report a default effort")
	}
}

func TestAcceptsEffort(t *testing.T) {
	if !AcceptsEffort("zai-glm-5-3", "") {
		t.Fatal("an absent level is always acceptable")
	}
	if AcceptsEffort("zai-glm-5-3", "medium") {
		t.Fatal("glm rejects medium upstream")
	}
	if !AcceptsEffort("zai-glm-5-3", "MAX") {
		t.Fatal("acceptance is case-insensitive")
	}
	if AcceptsEffort("codestral-latest", "high") {
		t.Fatal("codestral rejects every level")
	}
}

func TestNormalizeBodyNeverForwardsARejectedLevel(t *testing.T) {
	// glm: medium is a 400 upstream, so the wire body must carry a level the
	// model advertises.
	payload := jsonx.NewObj()
	payload.Set("model", "zai-glm-5-3")
	payload.Set("reasoning_effort", "medium")
	out := NormalizeBody(payload, "zai-glm-5-3")
	if level, _ := out.Str("reasoning_effort"); level != "low" {
		t.Fatalf("wire level = %q, want low", level)
	}

	// Vibe: only high|none, so low becomes high.
	payload = jsonx.NewObj()
	payload.Set("model", "mistral-vibe-cli-latest")
	payload.Set("reasoning_effort", "low")
	out = NormalizeBody(payload, "mistral-vibe-cli-latest")
	if level, _ := out.Str("reasoning_effort"); level != "high" {
		t.Fatalf("wire level = %q, want high", level)
	}

	// A model with no knob drops the field entirely.
	payload = jsonx.NewObj()
	payload.Set("model", "codestral-latest")
	payload.Set("reasoning_effort", "high")
	out = NormalizeBody(payload, "codestral-latest")
	if out.Has("reasoning_effort") {
		t.Fatal("codestral must not receive reasoning_effort")
	}
}
