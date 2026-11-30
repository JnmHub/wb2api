package mistral

import (
	"testing"
	"time"

	"wb2api/internal/store/accounts"
)

// The live upstream refills both budgets on the first of the month (UTC). A key
// that exhausted November must serve again in December without an operator
// clearing anything: that is what ResetSpendForMonth exists for.
func TestResetSpendForMonthRollsACrossedPeriod(t *testing.T) {
	nov := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	rec := AdoptKey(&accounts.Record{UID: "ms-1", Realm: "mistral"}, "mstrl_abcdefghijkl", ScopeVibe, 300)
	rec = WithUsage(rec, UsageRecord{SpentUSD: 300, Requests: 40, LastUsed: nov,
		Models: map[string]UsageRecord{"mistral-large-latest": {SpentUSD: 300, Requests: 40}}})

	if left, ok := RemainingUSD(rec); !ok || left != 0 {
		t.Fatalf("RemainingUSD = %v (ok=%v), want 0 -- the key must read as spent", left, ok)
	}

	dec := time.Date(2026, 12, 1, 0, 30, 0, 0, time.UTC)
	next, changed := ResetSpendForMonth(rec, dec)
	if !changed {
		t.Fatal("the period moved, the spend figure must roll over")
	}
	if got := ReadUsage(next).SpentUSD; got != 0 {
		t.Fatalf("SpentUSD after rollover = %v, want 0", got)
	}
	if got := UsageMonth(next); got != "2026-12" {
		t.Fatalf("UsageMonth = %q, want 2026-12", got)
	}
	if left, ok := RemainingUSD(next); !ok || left != 300 {
		t.Fatalf("RemainingUSD after rollover = %v (ok=%v), want 300", left, ok)
	}
	// The scope and the key must survive the rollover: it clears a counter, not
	// an identity.
	if cred := CredentialOf(next); cred.Key != "mstrl_abcdefghijkl" || cred.Scope != ScopeVibe {
		t.Fatalf("rollover damaged the credential: %+v", cred)
	}
	// The original record is untouched (copy-on-write).
	if got := ReadUsage(rec).SpentUSD; got != 300 {
		t.Fatalf("ResetSpendForMonth mutated its input: SpentUSD = %v", got)
	}
}

func TestResetSpendForMonthKeepsTheCurrentPeriod(t *testing.T) {
	at := time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC)
	rec := WithUsage(AdoptKey(&accounts.Record{UID: "ms-2", Realm: "mistral"}, "mstrl_abcdefghijkl", ScopeStudio, 30),
		UsageRecord{SpentUSD: 12, Requests: 5, LastUsed: at})
	next, changed := ResetSpendForMonth(rec, at.Add(6*24*time.Hour))
	if changed {
		t.Fatal("same month: the figure must not roll over")
	}
	if next != rec {
		t.Fatal("same month: the record must come back unchanged")
	}
	if left, _ := RemainingUSD(next); left != 18 {
		t.Fatalf("RemainingUSD = %v, want 18", left)
	}
}

// A record written before usageMonth existed keeps its figure: dropping it would
// silently hand back an allowance the key may already have spent.
func TestResetSpendForMonthLeavesUnstampedRecordsAlone(t *testing.T) {
	rec := AdoptKey(&accounts.Record{UID: "ms-3", Realm: "mistral"}, "mstrl_abcdefghijkl", ScopeStudio, 30)
	rec = WithMistralFields(rec, func(fields map[string]any) { fields["usedUsd"] = 29.5 })
	next, changed := ResetSpendForMonth(rec, time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC))
	if changed {
		t.Fatal("an unstamped record must keep its figure")
	}
	if got := ReadUsage(next).SpentUSD; got != 29.5 {
		t.Fatalf("SpentUSD = %v, want 29.5", got)
	}
}

func TestScopeOfKeyAndLabel(t *testing.T) {
	if got := ScopeOfKey("mstrl_vibe_abcdefgh"); got != ScopeVibe {
		t.Fatalf("ScopeOfKey = %q, want vibe", got)
	}
	if got := ScopeOfKey("mstrl_abcdefgh"); got != ScopeStudio {
		t.Fatalf("ScopeOfKey = %q, want studio", got)
	}
	if got := ScopeLabel(ScopeVibe); got != "Vibe $300" {
		t.Fatalf("ScopeLabel(vibe) = %q", got)
	}
	if got := FaceFor(""); got != float64(DefaultFaceStudio) {
		t.Fatalf("FaceFor(\"\") = %v, want the studio allowance", got)
	}
}
