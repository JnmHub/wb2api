package pool

import (
	"fmt"

	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/googleai"
)

// SaveGoogleAIRefresh applies a refreshed token to the latest account record,
// preserving concurrent account edits and rejecting a replaced OAuth device.
func SaveGoogleAIRefresh(p *Pool, a *Account, observed *accounts.Record, persist func(*accounts.Record) error,
	credential googleai.Credential) error {
	if a == nil {
		return fmt.Errorf("%w: nil Google AI account", accounts.ErrDeleted)
	}
	a.updMu.Lock()
	defer a.updMu.Unlock()
	if p != nil && p.Get(a.UID) != a {
		return accounts.ErrDeleted
	}
	current := a.Record()
	if current == nil {
		return accounts.ErrDeleted
	}
	if observed != nil {
		before, latest := googleai.CredentialOf(observed), googleai.CredentialOf(current)
		if before.RefreshToken != latest.RefreshToken || before.DPoPKey != latest.DPoPKey {
			return fmt.Errorf("%w: Google OAuth credential replaced", accounts.ErrConflict)
		}
	}
	next := googleai.ApplyCredential(current, credential)
	a.SetRecord(next)
	if persist != nil {
		if err := persist(next); err != nil {
			return fmt.Errorf("persist refreshed Google AI credential: %w", err)
		}
	}
	return nil
}
