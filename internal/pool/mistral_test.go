package pool

import (
	"testing"
	"time"

	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
)

// accountsRecord builds a minimal mistral record for the scheduling tests.
func accountsRecord(uid, key string, extra map[string]any) *accounts.Record {
	e := map[string]any{}
	for k, v := range extra {
		e[k] = v
	}
	if key != "" {
		e["apiKey"] = key
	}
	return &accounts.Record{UID: uid, Realm: realm.Mistral, AccessToken: key, Extra: e}
}

func TestEligibleScopesBeforeCutoff(t *testing.T) {
	before := func() time.Time { return mistral.DirectAPIStart().Add(-time.Hour) }
	got := EligibleScopes("", map[string]bool{mistral.ScopeVibe: true, mistral.ScopeStudio: true}, before)
	if len(got) != 2 || got[0] != mistral.ScopeVibe || got[1] != mistral.ScopeStudio {
		t.Fatalf("before cutoff = %v, want [vibe studio]", got)
	}
}

func TestEligibleScopesAfterCutoffFlipsToStudio(t *testing.T) {
	after := func() time.Time { return mistral.DirectAPIStart().Add(time.Hour) }
	got := EligibleScopes("", map[string]bool{mistral.ScopeVibe: true, mistral.ScopeStudio: true}, after)
	if len(got) != 2 || got[0] != mistral.ScopeStudio || got[1] != mistral.ScopeVibe {
		t.Fatalf("after cutoff = %v, want [studio vibe]", got)
	}
}

func TestEligibleScopesHonoursPinAndHoldings(t *testing.T) {
	now := time.Now
	if got := EligibleScopes("studio", map[string]bool{mistral.ScopeVibe: true}, now); len(got) != 1 || got[0] != mistral.ScopeStudio {
		t.Fatalf("pinned = %v, want [studio]", got)
	}
	if got := EligibleScopes("", map[string]bool{mistral.ScopeVibe: true}, now); len(got) != 1 || got[0] != mistral.ScopeVibe {
		t.Fatalf("vibe only = %v, want [vibe]", got)
	}
	if got := EligibleScopes("", map[string]bool{}, now); len(got) != 0 {
		t.Fatalf("no holdings = %v, want empty", got)
	}
}

func TestParseScopeRejectsUnknown(t *testing.T) {
	for _, in := range []string{"", "vibe", "studio", "VIBE", " api "} {
		if _, err := ParseScope(in); err != nil {
			t.Fatalf("ParseScope(%q) = %v", in, err)
		}
	}
	if _, err := ParseScope("pro"); err == nil {
		t.Fatal("ParseScope(pro) must fail")
	}
}

func TestMistralKeyUsableChecksBudgetAndRejection(t *testing.T) {
	rec := accountsRecord("ms-1", "mstrl_abcdefghijklmnop", map[string]any{"scope": "studio", "faceUsd": 30.0})
	if !MistralKeyUsable(rec) {
		t.Fatal("fresh key must be usable")
	}
	spent := accountsRecord("ms-2", "mstrl_abcdefghijklmnop", map[string]any{"scope": "studio", "faceUsd": 30.0, "usedUsd": 30.0})
	if MistralKeyUsable(spent) {
		t.Fatal("an exhausted budget must park the key")
	}
	dead := accountsRecord("ms-3", "mstrl_abcdefghijklmnop", map[string]any{"rejectedReason": "401"})
	if MistralKeyUsable(dead) {
		t.Fatal("a rejected key must stay parked")
	}
	if MistralKeyUsable(accountsRecord("ms-4", "", nil)) {
		t.Fatal("a record without a key must not be usable")
	}
}
