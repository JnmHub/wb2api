package pool

import (
	"testing"
	"time"

	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
)

// spentVibeRecord is a Vibe key whose allowance is gone: the state a 402 leaves
// behind. The pool must treat it as "this budget is empty", not "this key is
// dead", which is the whole point of the two-budget design.
func spentVibeRecord(uid string, spent float64) *accounts.Record {
	rec := mistral.AdoptKey(&accounts.Record{UID: uid, Realm: realm.Mistral, Enabled: true, Weight: 1},
		"mstrl_"+uid+"abcdefgh", mistral.ScopeVibe, 300)
	return mistral.WithUsage(rec, mistral.UsageRecord{SpentUSD: spent, Requests: 3, LastUsed: time.Now()})
}

func TestMistralScopeExhaustedOnlyWhenEveryKeyInItIsSpent(t *testing.T) {
	now := time.Now()
	live := mistral.AdoptKey(&accounts.Record{UID: "ms-live", Realm: realm.Mistral, Enabled: true, Weight: 1},
		"mstrl_liveabcdefgh", mistral.ScopeStudio, 30)
	p := New([]*accounts.Record{spentVibeRecord("ms-a", 300), live})
	if p.MistralScopeExhausted(mistral.ScopeVibe) != true {
		t.Fatal("vibe holds only a spent key: it must read as exhausted")
	}
	if p.MistralScopeExhausted(mistral.ScopeStudio) != false {
		t.Fatal("studio still has room: it must not read as exhausted")
	}
	// A disabled key does not keep a budget alive.
	dead := *live
	dead.Enabled = false
	p2 := New([]*accounts.Record{&dead})
	if !p2.MistralScopeExhausted(mistral.ScopeStudio) {
		t.Fatal("a disabled key must not count as headroom")
	}
	// A key refused for a non-budget reason is not "exhausted", it is broken:
	// switching budgets cannot repair it, so the scope reports no headroom.
	rejected := mistral.WithRejection(live, "401", now)
	p3 := New([]*accounts.Record{rejected})
	if !p3.MistralScopeExhausted(mistral.ScopeStudio) {
		t.Fatal("a rejected key must not count as headroom")
	}
}

// FocusMistralScope narrows the retry to the surviving budget: every key that
// spends from the other one is excluded from the pick.
func TestFocusMistralScopeExcludesTheOtherBudget(t *testing.T) {
	p := New([]*accounts.Record{
		spentVibeRecord("ms-v1", 300),
		mistral.AdoptKey(&accounts.Record{UID: "ms-s1", Realm: realm.Mistral, Enabled: true, Weight: 1},
			"mstrl_s1abcdefghij", mistral.ScopeStudio, 30),
	})
	ex := p.FocusMistralScope(mistral.ScopeStudio)
	if _, got := ex["ms-v1"]; !got {
		t.Fatal("the vibe key must be excluded when falling back to studio")
	}
	if _, got := ex["ms-s1"]; got {
		t.Fatal("the studio key must stay eligible")
	}
	if len(p.FocusMistralScope("")) != 0 {
		t.Fatal("an empty scope excludes nothing")
	}
}

func TestMistralOtherScopeAndRefresh(t *testing.T) {
	if got := MistralOtherScope(mistral.ScopeVibe); got != mistral.ScopeStudio {
		t.Fatalf("MistralOtherScope(vibe) = %q, want studio", got)
	}
	if got := MistralOtherScope(mistral.ScopeStudio); got != mistral.ScopeVibe {
		t.Fatalf("MistralOtherScope(studio) = %q, want vibe", got)
	}
	nov := time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC)
	want := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if got := MistralNextRefresh(nov); !got.Equal(want) {
		t.Fatalf("MistralNextRefresh = %v, want %v", got, want)
	}
	// On the first of the month the refresh is a month ahead, never in the past.
	first := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if got := MistralNextRefresh(first); !got.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("MistralNextRefresh(1st) = %v, want next month", got)
	}
}

// The fallback switch defaults to on: parking a whole channel while the other
// allowance is untouched is never what an operator wants.
func TestMistralAutoSwitchDefaultsOn(t *testing.T) {
	p := New(nil)
	if !p.MistralAutoSwitchEnabled() {
		t.Fatal("a fresh pool must fall through by default")
	}
	p.SetMistralAutoSwitch(false)
	if p.MistralAutoSwitchEnabled() {
		t.Fatal("the switch did not take")
	}
	p.SetMistralAutoSwitch(true)
	if !p.MistralAutoSwitchEnabled() {
		t.Fatal("the switch did not come back")
	}
	var nilPool *Pool
	if !nilPool.MistralAutoSwitchEnabled() {
		t.Fatal("a nil pool reports the default (on), never a nil dereference")
	}
}

func TestMistralKeyUsableIgnoresSpentQuotaCooldown(t *testing.T) {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	rec := mistral.AdoptKey(&accounts.Record{UID: "ms-cool", Realm: realm.Mistral, Enabled: true, Weight: 1},
		"mstrl_cool_test_key_1234567", mistral.ScopeVibe, 300)
	rec = mistral.WithUsage(rec, mistral.UsageRecord{SpentUSD: 5.78, Requests: 4, LastUsed: now})
	p := New([]*accounts.Record{rec})
	acc := p.Get("ms-cool")
	acc.NoteBalanceCooledUntil("mistral 额度全部耗尽", MistralNextRefresh(now), now)
	if !MistralKeyUsable(acc.Record()) {
		t.Fatal("key with RemainingUSD > 0 and no rejectedReason must still report MistralKeyUsable=true while balance-cooled")
	}
}

func TestSharedMistralWalletRefillLiftsBalanceCooldown(t *testing.T) {
	now := time.Now()
	funded := mistral.AdoptKey(&accounts.Record{UID: "ms", Realm: realm.Mistral}, "mstrl_test_wallet_key", mistral.ScopeVibe, 300)
	spent := mistral.MarkWalletExhausted(funded, mistral.ScopeVibe, now)
	spent = mistral.MarkWalletExhausted(spent, mistral.ScopeStudio, now)
	p := New([]*accounts.Record{spent})
	a := p.Get("ms")
	a.NoteBalanceCooledUntil("402", now.Add(time.Hour), now)
	p.ApplyChanges([]*accounts.Record{funded}, nil)
	if !a.BalanceCooledUntil().IsZero() || !a.Ready("model", now) {
		t.Fatal("positive peer wallet should release the exhausted key")
	}
}

func TestMistralDualWalletCooling(t *testing.T) {
	now := time.Now()
	key := mistral.AdoptKey(&accounts.Record{UID: "dual", Realm: realm.Mistral, Enabled: true}, "mstrl_test_wallet_key", mistral.ScopeStudio, 30)
	snap := &mistral.BudgetSnapshot{
		Vibe: &mistral.BudgetDetail{InitialBudget: 300, UsedUSD: 300, UsagePercentage: 100},
		API:  &mistral.BudgetDetail{InitialBudget: 30, UsedUSD: 30, UsagePercentage: 100},
	}
	spent := mistral.ApplyBudgetSnapshot(key, snap, now)
	// Old local spend may lag the official balance after a restart.
	spent = mistral.WithMistralFields(spent, func(fields map[string]any) { fields["usedUsd"] = 0.0 })
	a := NewAccount(spent)
	if a.State(now) != StatusCooling || a.Ready("", now) {
		t.Fatal("two empty wallets must be cooling and excluded from scheduling")
	}
	a.SetRecord(mistral.WithRejection(spent, "HTTP 401", now))
	if a.State(now) != StatusRestricted {
		t.Fatal("401 must take precedence over empty wallets")
	}
	snap.API.RemainingUSD = 10
	snap.API.UsedUSD = 20
	a.SetRecord(mistral.ApplyBudgetSnapshot(key, snap, now))
	if a.State(now) != StatusReady || !a.Ready("", now) {
		t.Fatal("a refilled active wallet must restore service")
	}
	snap.API.RemainingUSD = 0
	snap.API.UsedUSD = 30
	payg := true
	snap.APIPayg = &payg
	a.SetRecord(mistral.ApplyBudgetSnapshot(key, snap, now))
	if a.State(now) != StatusReady || !a.Ready("", now) {
		t.Fatal("subscription PAYG must keep a zero-balance wallet usable")
	}
}
