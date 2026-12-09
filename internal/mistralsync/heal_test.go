package mistralsync

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
)

func TestBalanceDueProbesRejectedKey(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	rec := mistral.AdoptKey(&accounts.Record{UID: "ms-rej", Realm: realm.Mistral, Enabled: true, Weight: 1},
		"mstrl_rejected_key_12345678", mistral.ScopeVibe, 300)
	rec = mistral.WithRejection(rec, "额度耗尽: API budget exhausted.", now.Add(-2*time.Hour))
	p := pool.New([]*accounts.Record{rec})
	svc := &Service{Pool: p, Now: func() time.Time { return now }}
	if !svc.BalanceDue(p.Get("ms-rej"), now) {
		t.Fatal("BalanceDue must still probe rejected Mistral keys so they can self-heal")
	}
}

func TestBalanceClearsRejectedReasonAndAutoSwitchesScope(t *testing.T) {
	now := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case mistral.BudgetPath:
			_, _ = w.Write([]byte(`{
				"vibe_budget":{"initial_budget":300,"usage_percentage":0,"currency":"USD","reset_at":"2027-01-01T00:00:00Z"},
				"api_budget":{"initial_budget":30,"usage_percentage":100,"currency":"USD","reset_at":"2027-01-01T00:00:00Z"}
			}`))
		case mistral.SubscriptionPath:
			_, _ = w.Write([]byte(`{"plan_name":"INDIVIDUAL","payg_enabled":false}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("WB_MISTRAL_BASE", srv.URL)

	rec := mistral.AdoptKey(&accounts.Record{UID: "ms-heal-bal", Realm: realm.Mistral, Enabled: true, Weight: 1},
		"mstrl_balance_heal_12345678", mistral.ScopeStudio, 30)
	rec = mistral.WithRejection(rec, "额度耗尽: API budget exhausted.", now.Add(-time.Hour))
	p := pool.New([]*accounts.Record{rec})
	acc := p.Get("ms-heal-bal")
	acc.NoteBalanceCooledUntil("cooled", now.Add(24*time.Hour), now)

	var persisted *accounts.Record
	svc := &Service{
		Pool:    p,
		Persist: func(r *accounts.Record) error { persisted = r; return nil },
		Now:     func() time.Time { return now },
	}
	if _, err := svc.Balance(context.Background(), acc); err != nil {
		t.Fatalf("Balance: %v", err)
	}
	live := acc.Record()
	if got := mistral.RejectedReason(live); got != "" {
		t.Fatalf("rejectedReason = %q, want cleared after successful Balance probe", got)
	}
	if got := mistral.ScopeOfRecord(live); got != mistral.ScopeVibe {
		t.Fatalf("scope = %q, want auto-switched back to vibe when vibe refilled", got)
	}
	if persisted == nil || mistral.RejectedReason(persisted) != "" {
		t.Fatalf("persisted record did not clear rejectedReason")
	}
	if until := acc.BalanceCooledUntil(); !until.IsZero() {
		t.Fatalf("balance cooldown not revived: %v", until)
	}
}

func TestMistral401RequiresManualRelease(t *testing.T) {
	now := time.Now()
	authorized := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !authorized {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"vibe_budget":{"initial_budget":300,"usage_percentage":0,"currency":"USD"}}`))
	}))
	defer srv.Close()
	t.Setenv("WB_MISTRAL_BASE", srv.URL)
	rec := mistral.AdoptKey(&accounts.Record{UID: "ms-risk", Realm: realm.Mistral, Enabled: true, Weight: 1}, "mstrl_local_test_key_12345", mistral.ScopeVibe, 300)
	p := pool.New([]*accounts.Record{rec})
	acc := p.Get(rec.UID)
	var saved *accounts.Record
	svc := &Service{Pool: p, Persist: func(r *accounts.Record) error { saved = r; return nil }}
	if _, err := svc.Balance(context.Background(), acc); !errors.Is(err, mistral.ErrKeyRejected) {
		t.Fatalf("401: %v", err)
	}
	authorized = true
	if _, err := svc.Balance(context.Background(), acc); err != nil {
		t.Fatal(err)
	}
	later := now.AddDate(0, 2, 0)
	if saved == nil || pool.NewAccount(saved).State(later) != pool.StatusRestricted || svc.BalanceDue(acc, later) || svc.CatalogueDue(acc, later) {
		t.Fatal("401 restriction did not survive balance refresh and reload")
	}
	acc.ClearCooldowns(false)
	if pool.MistralKeyUsable(acc.Record()) {
		t.Fatal("clearing cooldowns lifted the restriction")
	}
	if released := acc.ClearCooldowns(true); released == nil || !pool.MistralKeyUsable(released) {
		t.Fatal("manual release did not restore the key")
	}
}

func TestHealQuotaRejection(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	quotaRec := mistral.AdoptKey(&accounts.Record{UID: "ms-q", Realm: realm.Mistral, Enabled: true},
		"mstrl_quota_heal_1234567890", mistral.ScopeVibe, 300)
	quotaRec = mistral.WithRejection(quotaRec, "额度耗尽: API budget exhausted.", now.Add(-time.Hour))

	authRec := mistral.AdoptKey(&accounts.Record{UID: "ms-auth", Realm: realm.Mistral, Enabled: true},
		"mstrl_auth_dead_12345678901", mistral.ScopeVibe, 300)
	authRec = mistral.WithRejection(authRec, "Key 被上游拒绝", now.Add(-time.Hour))

	p := pool.New([]*accounts.Record{quotaRec, authRec})
	saved := map[string]*accounts.Record{}
	n := HealQuotaRejections(p, func(r *accounts.Record) error {
		saved[r.UID] = r
		return nil
	}, nil, now)
	if n != 1 {
		t.Fatalf("healed count = %d, want 1", n)
	}
	liveQ := p.Get("ms-q").Record()
	if got := mistral.RejectedReason(liveQ); got != "" {
		t.Fatalf("quota record rejectedReason = %q, want empty", got)
	}
	if note := mistral.MistralStringOf(mistral.MistralFields(liveQ), "billingNote"); note != "quota_recovered" {
		t.Fatalf("billingNote = %q, want quota_recovered", note)
	}
	if _, ok := saved["ms-q"]; !ok {
		t.Fatal("healed record was not persisted")
	}

	liveAuth := p.Get("ms-auth").Record()
	if got := mistral.RejectedReason(liveAuth); got != "Key 被上游拒绝" {
		t.Fatalf("auth-rejected record was altered: %q", got)
	}
	if _, ok := saved["ms-auth"]; ok {
		t.Fatal("auth-rejected record must not be modified")
	}
}
