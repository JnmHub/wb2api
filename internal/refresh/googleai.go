package refresh

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/googleai"
)

func (r *Refresher) refreshGoogleAI(ctx context.Context, a *pool.Account) error {
	rec := a.Record()
	cred := googleai.CredentialOf(rec)
	if cred.RefreshToken == "" || !cred.DPoPKey.Valid() {
		a.MarkTokenBad(true)
		return fmt.Errorf("%w (missing Google OAuth refresh token or DPoP key)", ErrNeedsLogin)
	}
	var hc *http.Client
	if r.Up != nil {
		hc = r.Up.LeaseHTTP1Client(a.UID, a.Proxy())
	}
	tokenURL := r.GoogleAITokenURL
	if tokenURL == "" && r.BaseURL != nil {
		tokenURL = r.BaseURL(a)
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	updated, err := googleai.RefreshToken(rctx, hc, tokenURL, cred, r.now())
	if err != nil {
		if errors.Is(err, googleai.ErrNeedsLogin) {
			a.MarkTokenBad(true)
			return fmt.Errorf("%w: %v", ErrNeedsLogin, err)
		}
		return err
	}
	if err := pool.SaveGoogleAIRefresh(r.Pool, a, rec, r.Persist, updated); err != nil {
		if errors.Is(err, accounts.ErrDeleted) || errors.Is(err, accounts.ErrConflict) {
			return err
		}
		r.logger().Warn("refreshed Google AI Ultra token could not be persisted", "account", short(a.UID), "err", err)
	}
	a.MarkTokenBad(false)
	return nil
}
