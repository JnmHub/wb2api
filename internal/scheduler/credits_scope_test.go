package scheduler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"wb2api/internal/codeartsync"
	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream/codearts"
)

func TestRefreshCreditsSkipsMistralAndCustomChannels(t *testing.T) {
	t.Cleanup(func() { realm.SetCustomChannels(nil) })
	realm.SetCustomChannels([]realm.CustomInfo{
		{ID: "zako", Name: "Zako", DefaultBaseURL: "https://zako.example"},
	})
	dir := t.TempDir()
	st := settings.Open(dir)
	p := pool.New([]*accounts.Record{
		{UID: "ms-1", Realm: realm.Mistral, AccessToken: "mstrl_abc", Enabled: true, Weight: 1},
		{UID: "cc-1", Realm: "zako", AccessToken: "sk-abc", Domain: "https://zako.example", Enabled: true, Weight: 1},
	})
	s := &Scheduler{
		Pool:     p,
		Settings: st,
		Now:      func() time.Time { return time.Now() },
	}
	// If stalest picked either mistral or custom, s.Ops is nil and fetchCredits would panic.
	if uid := s.RefreshCreditsOnce(context.Background()); uid != "" {
		t.Fatalf("expected RefreshCreditsOnce to skip mistral/custom, picked %q", uid)
	}

	// Independent custom channel refresh sweeps overdue custom accounts when CustomBalance is wired.
	var seen []string
	s.CustomBalance = func(_ context.Context, a *pool.Account) error {
		seen = append(seen, a.UID)
		return nil
	}
	if n := s.RefreshCustomBalances(context.Background(), 5); n != 1 || len(seen) != 1 || seen[0] != "cc-1" {
		t.Fatalf("RefreshCustomBalances = %d seen=%v, want 1 [cc-1]", n, seen)
	}
}

func TestCodeArtsBalanceRecoveryWithoutLocalCheckin(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	rec := &accounts.Record{UID: "hw", Realm: realm.CodeArts, AccessToken: "sts", ExpiresAt: now.Add(3 * time.Hour).Unix(),
		Extra: map[string]any{"codearts": map[string]any{"access_key_id": "AK", "secret_access_key": "SK"}}}
	p := pool.New([]*accounts.Record{rec})
	a := p.Get(rec.UID)
	a.MarkCreditsExhausted(now)
	a.NoteBalanceCooledUntil("402", now.Add(2*time.Hour), now)
	if a.State(now) != pool.StatusNoCredit || a.Ready("model", now) {
		t.Fatal("expected a blocked zero-credit account")
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != codearts.StatisticsPath {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			fmt.Fprint(w, `{"metrics":[]}`)
		default:
			fmt.Fprint(w, `{"metrics":[{"name":"usageBonusPackageCredit","show":true,"package_credit_remain":100}]}`)
		}
	}))
	defer srv.Close()
	s := &Scheduler{Pool: p, Settings: settings.Open(t.TempDir()), Now: func() time.Time { return now }}
	var saved *accounts.Record
	s.Channel = &codeartsync.Service{Pool: p, Base: srv.URL, Now: s.Now, Persist: func(r *accounts.Record) error { saved = r; return nil }}
	ctx := context.Background()
	now = now.Add(balanceRecoveryGap)
	if err := s.Settings.SetCreditsRefreshHours(0); err != nil {
		t.Fatal(err)
	}
	s.refreshCodeArtsBalances(ctx, 1)
	if calls.Load() != 0 {
		t.Fatal("background refresh ran with the interval disabled")
	}
	if err := s.Settings.SetCreditsRefreshHours(12); err != nil {
		t.Fatal(err)
	}
	if uid := s.RefreshCreditsOnce(ctx); uid != "" || calls.Load() != 0 {
		t.Fatal("CodeArts used the shared billing slot")
	}
	if n := s.refreshCodeArtsBalances(ctx, 1); n != 0 || calls.Load() != 1 || a.Ready("model", now) {
		t.Fatal("a failed read must leave the account blocked")
	}
	s.refreshCodeArtsBalances(ctx, 1)
	if calls.Load() != 1 {
		t.Fatal("retried before the failure backoff expired")
	}
	now = now.Add(balanceRecoveryGap)
	s.refreshCodeArtsBalances(ctx, 1)
	if calls.Load() != 2 || a.State(now) != pool.StatusNoCredit || a.Ready("model", now) {
		t.Fatal("a missing upstream balance must not release the account")
	}
	now = now.Add(balanceRecoveryGap)
	s.refreshCodeArtsBalances(ctx, 1)
	if calls.Load() != 3 || saved == nil || saved.Credits["remain"] != 100.0 || a.State(now) != pool.StatusReady || !a.Ready("model", now) {
		t.Fatal("expected the positive upstream balance to be saved, visible and schedulable")
	}
	now = now.Add(balanceRecoveryGap)
	s.refreshCodeArtsBalances(ctx, 1)
	if calls.Load() != 3 {
		t.Fatal("healthy account did not return to the configured refresh interval")
	}
}
