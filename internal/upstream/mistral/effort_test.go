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

	// A model confirmed to reject reasoning_effort drops the field entirely.
	payload = jsonx.NewObj()
	payload.Set("model", "codestral-latest")
	payload.Set("reasoning_effort", "high")
	out = NormalizeBody(payload, "codestral-latest")
	if out.Has("reasoning_effort") {
		t.Fatal("codestral must not receive reasoning_effort")
	}
}

func TestNormalizeBodyOffNoneAndPassthrough(t *testing.T) {
	// Models accepting "none" honor both "none" and "off" (and thinking:disabled)
	// by forwarding reasoning_effort="none".
	for _, model := range []string{"deepseek-v4-1-flash-1017", "devstral-latest", "magistral-small-latest", "mistral-vibe-cli-latest"} {
		for _, asked := range []string{"none", "off", "disabled"} {
			p := jsonx.NewObj()
			p.Set("model", model)
			p.Set("reasoning_effort", asked)
			out := NormalizeBody(p, model)
			if got, _ := out.Str("reasoning_effort"); got != "none" {
				t.Fatalf("%s asked=%q -> %q, want none", model, asked, got)
			}
		}
		// Unspecified stays absent (passthrough default).
		pEmpty := jsonx.NewObj()
		pEmpty.Set("model", model)
		if NormalizeBody(pEmpty, model).Has("reasoning_effort") {
			t.Fatalf("%s unspecified must omit reasoning_effort", model)
		}
	}

	// thinking: {"type": "disabled"} maps to "none" on models that support it.
	pDis := jsonx.NewObj()
	pDis.Set("model", "deepseek-v4-1-flash-1017")
	th := jsonx.NewObj()
	th.Set("type", "disabled")
	pDis.Set("thinking", th)
	outDis := NormalizeBody(pDis, "deepseek-v4-1-flash-1017")
	if got, _ := outDis.Str("reasoning_effort"); got != "none" {
		t.Fatalf("thinking disabled -> %q, want none", got)
	}

	// Models whose ladder does NOT include "none" (GLM / Large 4) drop off/none
	// to avoid upstream 400 code 3051.
	for _, model := range []string{"zai-glm-5-3", "mistral-large-4"} {
		for _, asked := range []string{"off", "none"} {
			p := jsonx.NewObj()
			p.Set("model", model)
			p.Set("reasoning_effort", asked)
			if out := NormalizeBody(p, model); out.Has("reasoning_effort") {
				t.Fatalf("%s asked=%q must drop reasoning_effort, got %#v", model, asked, out.Get("reasoning_effort"))
			}
		}
	}

	// Brand-new / unknown Mistral models pass through client reasoning_effort
	// instead of silently stripping it.
	pNew := jsonx.NewObj()
	pNew.Set("model", "mistral-future-9")
	pNew.Set("reasoning_effort", "medium")
	if got, _ := NormalizeBody(pNew, "mistral-future-9").Str("reasoning_effort"); got != "medium" {
		t.Fatalf("unknown model passthrough = %q, want medium", got)
	}
	pNewOff := jsonx.NewObj()
	pNewOff.Set("model", "mistral-future-9")
	pNewOff.Set("reasoning_effort", "off")
	if got, _ := NormalizeBody(pNewOff, "mistral-future-9").Str("reasoning_effort"); got != "none" {
		t.Fatalf("unknown model off -> %q, want none", got)
	}
}
