package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
)

// importMistralKey drives the paste-a-key endpoint and returns the decoded body.
func importMistralKey(t *testing.T, o *Operations, body map[string]any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/v2/mistral/accounts/import", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	o.mistralImportAccount(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// The panel's only way to add a mistral account is this endpoint: the key plus
// the budget it spends. A rejected call must leave the pool untouched.
func TestMistralImportStoresTheKeyWithItsBudget(t *testing.T) {
	p := pool.New(nil)
	var saved []*accounts.Record
	o := &Operations{Pool: p, Persist: func(rec *accounts.Record) error {
		saved = append(saved, rec)
		return nil
	}}
	t.Setenv("WB_MISTRAL_BASE", "http://127.0.0.1:1")

	code, body := importMistralKey(t, o, map[string]any{
		"key": "mstrl_abcdefghijklmnop", "scope": "vibe", "name": "work",
	})
	if code != http.StatusOK {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if body["ok"] != true {
		t.Fatalf("ok = %v, want true (body %v)", body["ok"], body)
	}
	uid, _ := body["uid"].(string)
	if uid == "" {
		t.Fatalf("no uid in %v", body)
	}
	acc := p.Get(uid)
	if acc == nil {
		t.Fatalf("account %q not in the pool", uid)
	}
	rec := acc.Record()
	if rec.Realm != realm.Mistral {
		t.Fatalf("realm = %q, want mistral", rec.Realm)
	}
	if rec.AccessToken != "mstrl_abcdefghijklmnop" {
		t.Fatalf("key not stored: %q", rec.AccessToken)
	}
	if rec.Nickname != "work" {
		t.Fatalf("nickname = %q, want work", rec.Nickname)
	}
	if got := mistral.ScopeOfRecord(rec); got != mistral.ScopeVibe {
		t.Fatalf("scope = %q, want vibe", got)
	}
	if got := mistral.FaceUSDOf(rec); got != float64(mistral.DefaultFaceVibe) {
		t.Fatalf("faceUsd = %v, want the vibe allowance", got)
	}
	if len(saved) == 0 {
		t.Fatal("the account was never persisted")
	}
}

func TestMistralImportRejectsSomethingThatIsNotAKey(t *testing.T) {
	p := pool.New(nil)
	o := &Operations{Pool: p}
	cases := map[string]map[string]any{
		"empty":     {"key": ""},
		"jwt":       {"key": "eyJhbGci.eyJzdWIi.sig"},
		"bad scope": {"key": "mstrl_abcdefghijklmnop", "scope": "vibe300x"},
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			code, _ := importMistralKey(t, o, body)
			if code == http.StatusOK {
				t.Fatalf("%s was accepted", name)
			}
			if p.Len() != 0 {
				t.Fatalf("%s left an account in the pool", name)
			}
		})
	}
}

// Re-importing the same key must land on the same record: the uid is derived
// from the key, so a second paste is a rotation, not a duplicate.
func TestMistralImportReusesTheRecordForTheSameKey(t *testing.T) {
	p := pool.New(nil)
	o := &Operations{Pool: p, Persist: func(*accounts.Record) error { return nil }}
	t.Setenv("WB_MISTRAL_BASE", "http://127.0.0.1:1")

	_, first := importMistralKey(t, o, map[string]any{"key": "mstrl_abcdefghijklmnop", "scope": "studio"})
	_, second := importMistralKey(t, o, map[string]any{"key": "mstrl_abcdefghijklmnop", "scope": "vibe", "name": "renamed"})
	if first["uid"] != second["uid"] {
		t.Fatalf("uid moved: %v -> %v", first["uid"], second["uid"])
	}
	if p.Len() != 1 {
		t.Fatalf("pool holds %d accounts for one key", p.Len())
	}
	rec := p.Get(first["uid"].(string)).Record()
	if got := mistral.ScopeOfRecord(rec); got != mistral.ScopeVibe {
		t.Fatalf("scope = %q, want the re-imported vibe", got)
	}
	if rec.Nickname != "renamed" {
		t.Fatalf("nickname = %q, want renamed", rec.Nickname)
	}
}

// The list view is what the panel renders: a spent budget must be visible there
// (and flagged), and the channel summary must call it spent so the operator is
// not left guessing why nothing serves.
func TestAccountViewReportsTheMistralBudget(t *testing.T) {
	now := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	rec := mistral.AdoptKey(&accounts.Record{UID: "ms-spent", Realm: realm.Mistral,
		Enabled: true, Weight: 1, AddedAt: float64(now.Add(-time.Hour).Unix())},
		"mstrl_abcdefghijklmnop", mistral.ScopeStudio, 30)
	rec = mistral.WithUsage(rec, mistral.UsageRecord{SpentUSD: 30, Requests: 9, LastUsed: now})
	p := pool.New([]*accounts.Record{rec})
	a := &Accounts{Pool: p, Today: &Today{}, Now: func() time.Time { return now }}
	view := a.view(p.Get("ms-spent"), now, false)
	budget, ok := view["mistral"].(map[string]any)
	if !ok {
		t.Fatalf("no mistral block in %v", view)
	}
	if budget["exhausted"] != true {
		t.Fatalf("exhausted = %v, want true", budget["exhausted"])
	}
	if view["budget_exhausted"] != mistral.ScopeStudio {
		t.Fatalf("budget_exhausted = %v, want studio", view["budget_exhausted"])
	}

	sum := a.mistralSummary(now)
	if sum["all_exhausted"] != true {
		t.Fatalf("all_exhausted = %v, want true", sum["all_exhausted"])
	}
	if sum["keys"] != 1 {
		t.Fatalf("keys = %v, want 1", sum["keys"])
	}
}

func TestMistralRealmSummaryAggregatesBothWalletsAcrossKeys(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	k1 := mistral.AdoptKey(&accounts.Record{UID: "ms-1", Realm: realm.Mistral, Enabled: true, Weight: 1},
		"mstrl_summary_key_1_abcdef", mistral.ScopeVibe, 300)
	k1 = mistral.ApplyBudgetSnapshot(k1, &mistral.BudgetSnapshot{
		Vibe: &mistral.BudgetDetail{InitialBudget: 300, UsedUSD: 5.86, RemainingUSD: 294.14, UsagePercentage: 1.95},
		API:  &mistral.BudgetDetail{InitialBudget: 30, UsedUSD: 11.07, RemainingUSD: 18.93, UsagePercentage: 36.90},
	}, now)
	k2 := mistral.AdoptKey(&accounts.Record{UID: "ms-2", Realm: realm.Mistral, Enabled: true, Weight: 1},
		"mstrl_summary_key_2_abcdef", mistral.ScopeVibe, 300)
	k3 := mistral.AdoptKey(&accounts.Record{UID: "ms-3", Realm: realm.Mistral, Enabled: true, Weight: 1},
		"mstrl_summary_key_3_abcdef", mistral.ScopeVibe, 300)

	p := pool.New([]*accounts.Record{k1, k2, k3})
	a := &Accounts{Pool: p, Today: &Today{}, Now: func() time.Time { return now }}
	rows := a.buildRealmRows(now, map[string]int{})
	if len(rows) != 1 || rows[0].Mistral == nil {
		t.Fatalf("expected 1 mistral realm row, got %+v", rows)
	}
	r := rows[0]
	// Total remain: (294.14+300+300) + (18.93+30+30) = 894.14 + 78.93 = 973.07
	if r.Remain != 973.07 {
		t.Fatalf("Remain = %v, want 973.07", r.Remain)
	}
	byScope := map[string]MistralScopeRow{}
	for _, s := range r.Mistral.Scopes {
		byScope[s.Scope] = s
	}
	vibe := byScope[mistral.ScopeVibe]
	if vibe.Keys != 3 || vibe.FaceUSD != 900 || vibe.LeftUSD != 894.14 || vibe.SpentUSD != 5.86 {
		t.Fatalf("vibe summary = %+v, want keys=3 face=900 left=894.14 spent=5.86", vibe)
	}
	studio := byScope[mistral.ScopeStudio]
	if studio.Keys != 3 || studio.FaceUSD != 90 || studio.LeftUSD != 78.93 || studio.SpentUSD != 11.07 {
		t.Fatalf("studio summary = %+v, want keys=3 face=90 left=78.93 spent=11.07", studio)
	}
}
