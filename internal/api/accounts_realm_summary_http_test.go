package api

import (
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

// TestSummaryEndpointCarriesEveryChannel exercises the endpoint the panel
// actually calls. The aggregation unit test proves the math; this one proves it
// reaches the wire in the shape the panel reads, with every channel present and
// none of them reported as a fake zero.
func TestSummaryEndpointCarriesEveryChannel(t *testing.T) {
	now := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	recs := []*accounts.Record{
		{UID: "wb-intl", Realm: realm.Intl, Enabled: true, Weight: 1, Credits: map[string]any{"remain": 80.0}},
		{UID: "wb-cn", Realm: realm.CN, Enabled: true, Weight: 1, Credits: map[string]any{"remain": 20.0}},
		{UID: "hw-1", Realm: realm.CodeArts, Enabled: true, Weight: 1},
		{UID: "rc-1", Realm: realm.Raccoon, Enabled: true, Weight: 1, Credits: map[string]any{"remain": 12.0}},
		mistral.WithUsage(mistral.AdoptKey(&accounts.Record{UID: "ms-1", Realm: realm.Mistral, Enabled: true, Weight: 1},
			"mstrl_abcdefghijklmno", mistral.ScopeVibe, 300),
			mistral.UsageRecord{SpentUSD: 60, Requests: 2, LastUsed: now}),
	}
	a := &Accounts{Pool: pool.New(recs), Today: &Today{}, Now: func() time.Time { return now }}

	rec := httptest.NewRecorder()
	a.summary(rec, httptest.NewRequest(http.MethodGet, "/api/v2/accounts/summary", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Total  int `json:"total"`
		Realms []struct {
			Realm        string  `json:"realm"`
			Label        string  `json:"label"`
			Unit         string  `json:"unit"`
			BalanceKnown bool    `json:"balance_known"`
			Remain       float64 `json:"remain"`
			Total        int     `json:"total"`
			Mistral      *struct {
				Scopes []struct {
					LeftUSD float64 `json:"left_usd"`
				} `json:"scopes"`
			} `json:"mistral"`
		} `json:"realms"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if body.Total != 5 {
		t.Fatalf("total = %d, want 5", body.Total)
	}
	if len(body.Realms) != 5 {
		t.Fatalf("realms = %d, want one per channel (5): %s", len(body.Realms), rec.Body.String())
	}
	want := []string{realm.Intl, realm.CN, realm.CodeArts, realm.Raccoon, realm.Mistral}
	for i, r := range body.Realms {
		if r.Realm != want[i] {
			t.Fatalf("realms[%d] = %q, want %q", i, r.Realm, want[i])
		}
		if r.Label == "" || r.Unit == "" {
			t.Fatalf("%s is missing its label or unit: %+v", r.Realm, r)
		}
		if r.Total != 1 {
			t.Fatalf("%s total = %d, want 1", r.Realm, r.Total)
		}
	}
	if body.Realms[2].BalanceKnown {
		t.Fatal("codearts must reach the panel as balance_known=false")
	}
	ms := body.Realms[4]
	if ms.Unit != "USD 额度" || ms.Remain != 270 {
		t.Fatalf("mistral row = %+v, want unit USD 额度 and 270 left (240 vibe + 30 direct)", ms)
	}
	if ms.Mistral == nil || len(ms.Mistral.Scopes) != 2 || ms.Mistral.Scopes[0].LeftUSD != 240 || ms.Mistral.Scopes[1].LeftUSD != 30 {
		t.Fatalf("mistral detail = %+v", ms.Mistral)
	}
}
