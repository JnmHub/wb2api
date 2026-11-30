package api

import (
	"context"
	"testing"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
)

// The accounts page draws one card per channel. Before this existed the row was
// hard-coded to intl/cn credits, so a pool made entirely of CodeArts or mistral
// accounts rendered a row of zeros -- indistinguishable from "no accounts".
func TestRealmRowsCoverEveryChannelInItsOwnUnit(t *testing.T) {
	now := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	intl := &accounts.Record{UID: "wb-1", Realm: realm.Intl, Enabled: true, Weight: 1,
		Credits: map[string]any{"remain": 120.0}}
	codearts := &accounts.Record{UID: "hw-1", Realm: realm.CodeArts, Enabled: true, Weight: 1}
	raccoon := &accounts.Record{UID: "rc-1", Realm: realm.Raccoon, Enabled: true, Weight: 1,
		Credits: map[string]any{"remain": 40.0, "unit": "积分"}}
	// A mistral key whose Vibe allowance is half spent and whose direct budget
	// is gone, so the row has to carry both figures.
	msVibe := mistral.WithUsage(
		mistral.AdoptKey(&accounts.Record{UID: "ms-v", Realm: realm.Mistral, Enabled: true, Weight: 1},
			"mstrl_vibeabcdefgh", mistral.ScopeVibe, 300),
		mistral.UsageRecord{SpentUSD: 150, Requests: 3, LastUsed: now})
	msStudio := mistral.WithUsage(
		mistral.AdoptKey(&accounts.Record{UID: "ms-s", Realm: realm.Mistral, Enabled: true, Weight: 1},
			"mstrl_studioabcdef", mistral.ScopeStudio, 30),
		mistral.UsageRecord{SpentUSD: 30, Requests: 1, LastUsed: now})

	p := pool.New([]*accounts.Record{intl, codearts, raccoon, msVibe, msStudio})
	a := &Accounts{Pool: p, Today: &Today{}, Now: func() time.Time { return now }}
	rows := a.buildRealmRows(now, map[string]int{realm.Intl: 1, realm.Mistral: 2})

	if len(rows) != 4 {
		t.Fatalf("rows = %d, want one per channel that holds a key (4): %+v", len(rows), rows)
	}
	byRealm := map[string]RealmRow{}
	for _, r := range rows {
		byRealm[r.Realm] = r
	}
	// Order follows realmOrder so the page does not reshuffle between polls.
	if rows[0].Realm != realm.Intl || rows[1].Realm != realm.CodeArts || rows[2].Realm != realm.Raccoon || rows[3].Realm != realm.Mistral {
		t.Fatalf("order = %v", []string{rows[0].Realm, rows[1].Realm, rows[2].Realm, rows[3].Realm})
	}
	if got := byRealm[realm.Intl]; !got.BalanceKnown || got.Remain != 120 || got.Unit != "积分" || got.Keys != 1 {
		t.Fatalf("intl row = %+v", got)
	}
	// CodeArts has no balance endpoint: reporting a zero would read as spent.
	if got := byRealm[realm.CodeArts]; got.BalanceKnown {
		t.Fatalf("codearts must report balance_known=false, got %+v", got)
	}
	if got := byRealm[realm.Raccoon]; !got.BalanceKnown || got.Remain != 40 {
		t.Fatalf("raccoon row = %+v", got)
	}
	ms := byRealm[realm.Mistral]
	if !ms.BalanceKnown || ms.Unit != "USD 额度" {
		t.Fatalf("mistral row = %+v", ms)
	}
	// Each Mistral key carries BOTH Vibe ($300) and Direct API ($30):
	// msVibe: vibe=$150 + api=$30; msStudio: vibe=$300 + api=$0 => total $480.
	if ms.Remain != 480 {
		t.Fatalf("mistral remain = %v, want 480 (vibe 150+300 + direct 30+0)", ms.Remain)
	}
	if ms.Mistral == nil || len(ms.Mistral.Scopes) != 2 {
		t.Fatalf("mistral detail missing: %+v", ms.Mistral)
	}
	for _, s := range ms.Mistral.Scopes {
		switch s.Scope {
		case mistral.ScopeVibe:
			if s.Keys != 2 || s.FaceUSD != 600 || s.LeftUSD != 450 || s.Exhausted != 0 {
				t.Fatalf("vibe scope = %+v", s)
			}
		case mistral.ScopeStudio:
			if s.Keys != 2 || s.FaceUSD != 60 || s.LeftUSD != 30 || s.Exhausted != 1 {
				t.Fatalf("direct scope = %+v", s)
			}
		}
	}
	if ms.Zero != 0 {
		t.Fatalf("mistral zero = %d, want 0 (neither key exhausted both wallets)", ms.Zero)
	}
}

// A deployment with no accounts of a channel must not grow an empty card.
func TestRealmRowsSkipChannelsWithoutAccounts(t *testing.T) {
	now := time.Now()
	p := pool.New([]*accounts.Record{{UID: "wb-1", Realm: realm.CN, Enabled: true, Weight: 1,
		Credits: map[string]any{"remain": 5.0}}})
	a := &Accounts{Pool: p, Today: &Today{}, Now: func() time.Time { return now }}
	rows := a.buildRealmRows(now, nil)
	if len(rows) != 1 || rows[0].Realm != realm.CN {
		t.Fatalf("rows = %+v, want only cn", rows)
	}
}

func TestRealmUnitWording(t *testing.T) {
	cases := map[string]string{
		realm.Intl:     "积分",
		realm.CN:       "积分",
		realm.CodeArts: "积分（签到）",
		realm.Raccoon:  "积分",
		realm.Mistral:  "USD 额度",
	}
	for r, want := range cases {
		if got := realmUnit(r); got != want {
			t.Fatalf("realmUnit(%q) = %q, want %q", r, got, want)
		}
	}
}

func TestMistralRealmRowAlwaysHasTwoScopesAndSetScopeUpdatesFaceUSD(t *testing.T) {
	now := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	rec := mistral.AdoptKey(&accounts.Record{UID: "ms-only", Realm: realm.Mistral, Enabled: true, Weight: 1},
		"mstrl_plainkey123456", mistral.ScopeStudio, 30)
	p := pool.New([]*accounts.Record{rec})
	a := &Accounts{Pool: p, Today: &Today{}, Now: func() time.Time { return now }}

	// Batch switch scope from studio ($30) to vibe ($300) must also update faceUsd.
	fn, err := a.batchFn(batchReq{Action: "set_mistral_scope", UIDs: []string{"ms-only"}, Params: map[string]any{"scope": "vibe"}})
	if err != nil {
		t.Fatalf("batchFn(set_mistral_scope): %v", err)
	}
	if err := fn(context.Background(), "ms-only"); err != nil {
		t.Fatalf("set_mistral_scope exec: %v", err)
	}
	updated := p.Get("ms-only").Record()
	if got := mistral.ScopeOfRecord(updated); got != mistral.ScopeVibe {
		t.Fatalf("scope = %q, want vibe", got)
	}
	if got := mistral.FaceUSDOf(updated); got != 300 {
		t.Fatalf("faceUsd = %v, want 300", got)
	}
	if raw := mistral.MistralFields(updated)["faceUsd"]; raw != 300.0 {
		t.Fatalf("persisted faceUsd = %#v, want 300.0", raw)
	}

	// Summary row aggregates BOTH Vibe ($300) and Direct API ($30) wallets for the key.
	rows := a.buildRealmRows(now, nil)
	if len(rows) != 1 || rows[0].Mistral == nil {
		t.Fatalf("unexpected rows: %+v", rows)
	}
	ms := rows[0]
	if ms.Remain != 330 {
		t.Fatalf("remain = %v, want 330 ($300 vibe + $30 studio)", ms.Remain)
	}
	if len(ms.Mistral.Scopes) != 2 {
		t.Fatalf("scopes len = %d, want 2: %+v", len(ms.Mistral.Scopes), ms.Mistral.Scopes)
	}
	if ms.Mistral.Scopes[0].Scope != mistral.ScopeVibe || ms.Mistral.Scopes[0].Keys != 1 || ms.Mistral.Scopes[0].LeftUSD != 300 {
		t.Fatalf("first scope = %+v, want vibe with $300", ms.Mistral.Scopes[0])
	}
	if ms.Mistral.Scopes[1].Scope != mistral.ScopeStudio || ms.Mistral.Scopes[1].Keys != 1 || ms.Mistral.Scopes[1].LeftUSD != 30 {
		t.Fatalf("second scope = %+v, want studio with $30", ms.Mistral.Scopes[1])
	}
	if ms.Mistral.Preferred != mistral.ScopeVibe || ms.Mistral.AllExhausted {
		t.Fatalf("preferred=%q exhausted=%v", ms.Mistral.Preferred, ms.Mistral.AllExhausted)
	}
}

func TestFilterBatchRealmAllowsCustomRefreshCredits(t *testing.T) {
	t.Cleanup(func() { realm.SetCustomChannels(nil) })
	realm.SetCustomChannels([]realm.CustomInfo{{ID: "zako", Name: "Zako", DefaultBaseURL: "https://zako.example"}})
	p := pool.New([]*accounts.Record{
		{UID: "cc-1", Realm: "zako", Enabled: true, Weight: 1, AccessToken: "sk-1"},
		{UID: "cc-2", Realm: "zako", Enabled: true, Weight: 1, AccessToken: "sk-2"},
	})
	a := &Accounts{Pool: p}
	got, msg := a.filterBatchRealm("refresh_credits", []string{"cc-1", "cc-2"})
	if msg != "" || len(got) != 2 {
		t.Fatalf("filterBatchRealm(refresh_credits) = (%v, %q), want 2 custom accounts", got, msg)
	}
}
