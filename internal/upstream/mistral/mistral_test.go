package mistral

import (
	"testing"

	"wb2api/internal/store/accounts"
)

func sampleRecord(extra map[string]any) *accounts.Record {
	e := map[string]any{}
	for k, v := range extra {
		e[k] = v
	}
	return &accounts.Record{UID: "ms-1", Realm: "mistral", AccessToken: "mstrl_abcdefghijklmnop", Extra: e}
}

func TestScopeOfRecordFollowsFaceAndExplicitKind(t *testing.T) {
	if got := ScopeOfRecord(sampleRecord(map[string]any{"faceUsd": 300.0})); got != ScopeVibe {
		t.Fatalf("face 300 -> %q, want vibe", got)
	}
	if got := ScopeOfRecord(sampleRecord(map[string]any{"faceUsd": 30.0})); got != ScopeStudio {
		t.Fatalf("face 30 -> %q, want studio", got)
	}
	if got := ScopeOfRecord(sampleRecord(map[string]any{"faceUsd": 300.0, "kind": "studio"})); got != ScopeStudio {
		t.Fatalf("explicit kind -> %q, want studio", got)
	}
	if got := ScopeOfRecord(sampleRecord(nil)); got != ScopeStudio {
		t.Fatalf("empty -> %q, want studio", got)
	}
}

func TestFaceUSDDefaultsPerScope(t *testing.T) {
	if v := FaceUSDOf(sampleRecord(map[string]any{"scope": "vibe"})); v != DefaultFaceVibe {
		t.Fatalf("vibe face = %v, want %v", v, DefaultFaceVibe)
	}
	if v := FaceUSDOf(sampleRecord(map[string]any{"scope": "studio"})); v != DefaultFaceStudio {
		t.Fatalf("studio face = %v, want %v", v, DefaultFaceStudio)
	}
	// Stale faceUsd left over from switching scope must self-heal to the new scope's allowance.
	if v := FaceUSDOf(sampleRecord(map[string]any{"scope": "vibe", "faceUsd": 30.0})); v != DefaultFaceVibe {
		t.Fatalf("vibe with stale studio face = %v, want %v", v, DefaultFaceVibe)
	}
	if v := FaceUSDOf(sampleRecord(map[string]any{"scope": "studio", "faceUsd": 300.0})); v != DefaultFaceStudio {
		t.Fatalf("studio with stale vibe face = %v, want %v", v, DefaultFaceStudio)
	}
	// Explicit non-default custom face value is preserved.
	if v := FaceUSDOf(sampleRecord(map[string]any{"scope": "vibe", "faceUsd": 150.0})); v != 150.0 {
		t.Fatalf("custom vibe face = %v, want 150", v)
	}
}

func TestCanonicalResolvesAliasesAndPrefixes(t *testing.T) {
	for in, want := range map[string]string{
		"deepseek-v4.1-flash":      "deepseek-v4-1-flash-1017",
		"DeepSeek-V4.1-Flash-1017": "deepseek-v4-1-flash-1017",
		"mistral/mistral-large-4":  "mistral-large-4",
		"MISTRAL-SMALL-LATEST":     "mistral-small-latest",
	} {
		if got := Canonical(in); got != want {
			t.Fatalf("Canonical(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCompleteModelFillsUnknownPrefixes(t *testing.T) {
	p := CompleteModel("devstral-medium-2601")
	if p.ContextWindow <= 0 || p.MaxTokens <= 0 {
		t.Fatalf("devstral prefix incomplete: %+v", p)
	}
	p = CompleteModel("zai-glm-9-experimental")
	if p.ContextWindow != 1_000_000 {
		t.Fatalf("glm prefix context = %d", p.ContextWindow)
	}
	p = CompleteModel("mystery-model")
	if p.ContextWindow <= 0 || p.MaxTokens <= 0 || len(p.Input) == 0 {
		t.Fatalf("unknown model incomplete: %+v", p)
	}
}

func TestComputeCostAppliesCacheDiscount(t *testing.T) {
	price := Pricing{In: 2, Out: 6, Cached: 0.2}
	usd, priced := ComputeCost(&Usage{Input: 1_000_000, Output: 0, Cached: 1_000_000}, price)
	if !priced {
		t.Fatal("priced = false")
	}
	if usd < 0.199 || usd > 0.201 {
		t.Fatalf("all-cached cost = %v, want 0.2", usd)
	}
	usd, _ = ComputeCost(&Usage{Input: 1_000_000, Output: 1_000_000}, price)
	if usd < 7.99 || usd > 8.01 {
		t.Fatalf("fresh cost = %v, want 8", usd)
	}
	if _, ok := ComputeCost(&Usage{Input: 10}, Pricing{}); ok {
		t.Fatal("an empty price table must not price anything")
	}
}
