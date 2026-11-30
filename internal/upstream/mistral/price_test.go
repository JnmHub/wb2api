package mistral

import "testing"

// The shipped table must match https://docs.mistral.ai/inference/pricing as
// read on 2026-11-30. These are the rows an operator sees costed in the panel,
// so a silent drift is a wrong bill, not a cosmetic difference.
func TestPriceForMatchesThePublishedTariff(t *testing.T) {
	cases := []struct {
		id   string
		want Pricing
	}{
		{"glm-5-3-flash", Pricing{In: 0.15, Out: 0.5, Cached: 0.03}},
		{"zai-glm-5-3-flash", Pricing{In: 0.15, Out: 0.5, Cached: 0.03}},
		{"deepseek-v4-1-flash-1017", Pricing{In: 0.3, Out: 1.2, Cached: 0.007}},
		{"glm-5-3", Pricing{In: 1.4, Out: 4.4, Cached: 0.14}},
		{"mistral-small-latest", Pricing{In: 0.15, Out: 0.6}},
		{"mistral-large-latest", Pricing{In: 0.7, Out: 2.1, Cached: 0.07}},
		{"ministral-14b-latest", Pricing{In: 0.2, Out: 0.2}},
		{"ministral-8b-latest", Pricing{In: 0.15, Out: 0.15}},
		{"ministral-3b-latest", Pricing{In: 0.1, Out: 0.1}},
		{"codestral-latest", Pricing{In: 0.3, Out: 0.9}},
		{"codestral-embed", Pricing{In: 0.15}},
		{"mistral-embed", Pricing{In: 0.1}},
	}
	for _, c := range cases {
		got, ok := PriceFor(c.id)
		if !ok {
			t.Errorf("PriceFor(%q) reported unpriced", c.id)
			continue
		}
		if got != c.want {
			t.Errorf("PriceFor(%q) = %+v, want %+v", c.id, got, c.want)
		}
	}
}

// A versioned id must not be priced as a neighbouring family: longest prefix
// wins, and the generalist rows are keyed to the ids the upstream serves.
func TestPriceForPrefersTheLongestPrefix(t *testing.T) {
	small, _ := PriceFor("mistral-small-2603")
	if small != (Pricing{In: 0.15, Out: 0.6}) {
		t.Fatalf("mistral-small-2603 = %+v", small)
	}
	// The old table priced every "mistral-medium" at 0.4/2; Medium 3.5 is not on
	// the current list, so it keeps the legacy row instead of inheriting a
	// generalist family rate.
	medium, ok := PriceFor("mistral-medium-latest")
	if !ok || medium.In != 0.4 {
		t.Fatalf("mistral-medium-latest = %+v ok=%v", medium, ok)
	}
}

// An id the list does not carry stays unpriced rather than costed at zero,
// which would look free in the panel.
func TestPriceForUnknownIsUnpriced(t *testing.T) {
	if _, ok := PriceFor("totally-unknown-model"); ok {
		t.Fatal("an unknown id must not be priced")
	}
}
