package openai

import (
	"net/http/httptest"
	"testing"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
)

// shotRecord is one key with the given budget and spend.
func shotRecord(uid, scope string, face, spent float64) *accounts.Record {
	rec := mistral.AdoptKey(&accounts.Record{UID: uid, Realm: realm.Mistral, Enabled: true, Weight: 1},
		"mstrl_"+uid+"abcdefgh", scope, face)
	return mistral.WithUsage(rec, mistral.UsageRecord{SpentUSD: spent, Requests: 2, LastUsed: time.Now()})
}

// A 402 on the Vibe budget must switch the request to the Studio budget instead
// of parking the channel: that is the whole reason both allowances live in one
// pool. The retry has to exclude the spent budget's keys, or the next pick lands
// on the same key and earns the same 402.
func TestSwitchMistralScopeFallsThroughToTheOtherBudget(t *testing.T) {
	spent := shotRecord("ms-v1", mistral.ScopeVibe, 300, 300)
	live := shotRecord("ms-s1", mistral.ScopeStudio, 30, 1)
	p := pool.New([]*accounts.Record{spent, live})
	h := &Handler{Pool: p}
	q := &request{}

	if !h.switchMistralScope(q, p.Get("ms-v1"), mistral.ScopeVibe, time.Now()) {
		t.Fatal("the studio budget still had room: the request must fall through")
	}
	if q.mistralScope != mistral.ScopeStudio {
		t.Fatalf("q.mistralScope = %q, want studio", q.mistralScope)
	}
	if _, denied := q.keyDenied["ms-v1"]; !denied {
		t.Fatal("the spent budget's key must be excluded from the retry")
	}
	if _, denied := q.keyDenied["ms-s1"]; denied {
		t.Fatal("the surviving budget's key must stay eligible")
	}
	// A second 402 on the fallback must not bounce back to the first budget.
	p.Update("ms-s1", func(r *accounts.Record) { *r = *shotRecord("ms-s1", mistral.ScopeStudio, 30, 30) })
	if h.switchMistralScope(q, p.Get("ms-s1"), mistral.ScopeStudio, time.Now()) {
		t.Fatal("both budgets are spent: the channel must cool, not switch again")
	}
}

func TestSwitchMistralScopeRespectsTheOffSwitch(t *testing.T) {
	spent := shotRecord("ms-v1", mistral.ScopeVibe, 300, 300)
	live := shotRecord("ms-s1", mistral.ScopeStudio, 30, 0)
	p := pool.New([]*accounts.Record{spent, live})
	p.SetMistralAutoSwitch(false)
	h := &Handler{Pool: p}
	q := &request{}
	if h.switchMistralScope(q, p.Get("ms-v1"), mistral.ScopeVibe, time.Now()) {
		t.Fatal("the operator turned the fallback off: it must not switch")
	}
	if q.mistralScope != "" {
		t.Fatalf("q.mistralScope = %q, want it untouched", q.mistralScope)
	}
}

// requestRealm must accept the channel, or a mistral-only deployment cannot
// route a request at all.
func TestRequestRealmAcceptsMistral(t *testing.T) {
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r.Header.Set("X-Realm", "mistral")
	if got := requestRealm(r, nil); got != realm.Mistral {
		t.Fatalf("requestRealm = %q, want mistral", got)
	}
	q := httptest.NewRequest("POST", "/v1/chat/completions?realm=Mistral", nil)
	if got := requestRealm(q, nil); got != realm.Mistral {
		t.Fatalf("requestRealm(?realm=) = %q, want mistral", got)
	}
}
