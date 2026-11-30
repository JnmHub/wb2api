package scheduler

import (
	"context"
	"testing"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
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
}
