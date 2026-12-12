package pool

import (
	"errors"
	"testing"

	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/googleai"
)

func TestSaveGoogleAIRefreshPreservesAccountEdits(t *testing.T) {
	key := googleai.DPoPKey{Kty: "EC", Crv: "P-256", X: "x", Y: "y", D: "d"}
	rec := &accounts.Record{
		UID: "google-account", Realm: realm.GoogleAIPlan, Enabled: true, Weight: 1,
		AccessToken: "old-access", RefreshToken: "refresh-token",
		Extra: map[string]any{"google_ai_plan": map[string]any{
			"sub": "subject", "dpop_key": map[string]any{"kty": key.Kty, "crv": key.Crv, "x": key.X, "y": key.Y, "d": key.D},
		}},
	}
	p := New([]*accounts.Record{rec})
	a := p.Get(rec.UID)
	observed := a.Record()

	concurrent := *observed
	concurrent.Weight = 5
	a.SetRecord(&concurrent)
	updated := googleai.Credential{AccessToken: "new-access", RefreshToken: "refresh-token", DPoPKey: key}
	if err := SaveGoogleAIRefresh(p, a, observed, nil, updated); err != nil {
		t.Fatalf("SaveGoogleAIRefresh() failed: %v", err)
	}
	got := a.Record()
	if got.Weight != 5 || got.AccessToken != "new-access" {
		t.Fatalf("record after refresh = weight %d, access token %q", got.Weight, got.AccessToken)
	}
}

func TestSaveGoogleAIRefreshRejectsReplacedCredential(t *testing.T) {
	key := googleai.DPoPKey{Kty: "EC", Crv: "P-256", X: "x", Y: "y", D: "d"}
	rec := &accounts.Record{
		UID: "google-account", Realm: realm.GoogleAIPlan, Enabled: true,
		AccessToken: "old-access", RefreshToken: "old-refresh",
		Extra: map[string]any{"google_ai_plan": map[string]any{
			"sub": "subject", "dpop_key": map[string]any{"kty": key.Kty, "crv": key.Crv, "x": key.X, "y": key.Y, "d": key.D},
		}},
	}
	p := New([]*accounts.Record{rec})
	a := p.Get(rec.UID)
	observed := a.Record()

	replaced := googleai.ApplyCredential(observed, googleai.Credential{
		AccessToken: "replacement-access", RefreshToken: "replacement-refresh", DPoPKey: key,
	})
	a.SetRecord(replaced)
	err := SaveGoogleAIRefresh(p, a, observed, nil, googleai.Credential{
		AccessToken: "stale-access", RefreshToken: "old-refresh", DPoPKey: key,
	})
	if !errors.Is(err, accounts.ErrConflict) {
		t.Fatalf("SaveGoogleAIRefresh() error = %v, want credential conflict", err)
	}
	if got := a.Record().AccessToken; got != "replacement-access" {
		t.Fatalf("stale refresh replaced current access token with %q", got)
	}
}
