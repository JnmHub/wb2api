package realm

import "testing"

func TestInflightForMistralNotTruncatedByGlobalLimit(t *testing.T) {
	t.Setenv("WB_MISTRAL_INFLIGHT", "")
	t.Setenv("WB_CODEARTS_INFLIGHT", "3")
	t.Setenv("WB_RACCOON_INFLIGHT", "2")

	// Under Compose default WB_REDIS_INFLIGHT=8, Mistral must keep its own
	// high-concurrency default (100) while WorkBuddy/CodeArts/Raccoon keep 8/3/2.
	if got := InflightFor(Mistral, 8); got != DefaultMistralInflight {
		t.Fatalf("InflightFor(mistral, 8) = %d, want %d", got, DefaultMistralInflight)
	}
	if got := InflightFor(Mistral, 0); got != DefaultMistralInflight {
		t.Fatalf("InflightFor(mistral, 0) = %d, want %d", got, DefaultMistralInflight)
	}
	if got := InflightFor(Intl, 8); got != 8 {
		t.Fatalf("InflightFor(intl, 8) = %d, want 8", got)
	}
	if got := InflightFor(CodeArts, 8); got != 3 {
		t.Fatalf("InflightFor(codearts, 8) = %d, want 3", got)
	}
	if got := InflightFor(Raccoon, 8); got != 2 {
		t.Fatalf("InflightFor(raccoon, 8) = %d, want 2", got)
	}

	// Explicit WB_MISTRAL_INFLIGHT override still works, and 0 falls back to global.
	t.Setenv("WB_MISTRAL_INFLIGHT", "64")
	if got := InflightFor(Mistral, 8); got != 64 {
		t.Fatalf("InflightFor(mistral, 8) with WB_MISTRAL_INFLIGHT=64 = %d, want 64", got)
	}
	t.Setenv("WB_MISTRAL_INFLIGHT", "0")
	if got := InflightFor(Mistral, 8); got != 8 {
		t.Fatalf("InflightFor(mistral, 8) with WB_MISTRAL_INFLIGHT=0 = %d, want 8", got)
	}

	// Custom channel with explicit DefaultInflight > 0 is also not truncated to 8.
	t.Cleanup(func() { SetCustomChannels(nil) })
	SetCustomChannels([]CustomInfo{{ID: "fast-custom", Name: "Fast", DefaultInflight: 50}})
	if got := InflightFor("fast-custom", 8); got != 50 {
		t.Fatalf("InflightFor(fast-custom, 8) = %d, want 50", got)
	}
}
