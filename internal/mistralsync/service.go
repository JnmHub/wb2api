// Package mistralsync keeps the mistral channel's per-key state fresh: the
// model catalogue each key may call and the plan/credit figures the upstream
// exposes.
//
// The channel has no daily chore (the $300 Vibe and $30 Studio allowances are
// monthly and granted by the subscription itself), so this service does exactly
// two things:
//
//   - Discover reads GET /v1/models once per key and stores the ids so a client
//     cannot be sent a model the key would refuse with a 400.
//   - Balance reads GET /v1/billing/subscription and, when the deployment
//     reports no credit figure, leaves the local estimate in charge. A failed
//     probe never marks a key.
//
// Nothing here refreshes a credential: an API key is opaque and has no refresh
// grant, so a rejected key is parked until the operator imports a new one.
package mistralsync

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
)

// DefaultCatalogueInterval is how long one key's catalogue is trusted.
const DefaultCatalogueInterval = 12 * time.Hour

// Service is the channel's operation surface, shared by the panel, the scheduler
// and the background scan so none of them implements the same call twice.
type Service struct {
	Pool    *pool.Pool
	Persist func(*accounts.Record) error
	Log     *slog.Logger

	// Client overrides the upstream client (tests, staging).
	Client *mistral.Client
	// Interval overrides DefaultCatalogueInterval.
	Interval time.Duration
	// Now overrides the clock (tests).
	Now func() time.Time

	mu   sync.Mutex
	busy map[string]bool
}

func (s *Service) logger() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) interval() time.Duration {
	if s.Interval > 0 {
		return s.Interval
	}
	return DefaultCatalogueInterval
}

func (s *Service) client() *mistral.Client {
	if s.Client != nil {
		return s.Client
	}
	return mistral.New(nil)
}

// Discover reads one key's catalogue and stores it. Concurrent calls for the
// same key collapse: the upstream answers a burst with a 429 that says nothing
// about the key.
func (s *Service) Discover(ctx context.Context, acc *pool.Account) ([]mistral.Model, error) {
	if acc == nil {
		return nil, errors.New("账号不存在")
	}
	rec := acc.Record()
	if !realm.IsMistral(rec.Realm) {
		return nil, errors.New("仅 mistral 渠道支持刷新模型目录")
	}
	if !s.lock(acc.UID) {
		return nil, errors.New("该账号的模型目录正在刷新，请稍后")
	}
	defer s.unlock(acc.UID)

	models, err := mistral.Discover(ctx, s.client(), rec, s.persist)
	if err != nil {
		if errors.Is(err, mistral.ErrKeyRejected) && s.Persist != nil {
			_ = s.Persist(mistral.WithRejection(rec, "Key 被上游拒绝", s.now()))
		}
		return nil, err
	}
	// A successful read clears an earlier rejection: the operator may have
	// topped the key up, which is exactly what the button is for.
	if current := acc.Record(); mistral.RejectedReason(current) != "" && s.Persist != nil {
		_ = s.Persist(mistral.WithRejection(current, "", s.now()))
	}
	return models, nil
}

// Balance refreshes the plan/credit figures of one key. A deployment that
// reports no credit figure returns a plan with HasCredit=false; the caller keeps
// its local estimate.
func (s *Service) Balance(ctx context.Context, acc *pool.Account) (*mistral.Plan, error) {
	if acc == nil {
		return nil, errors.New("账号不存在")
	}
	rec := acc.Record()
	if !realm.IsMistral(rec.Realm) {
		return nil, errors.New("仅 mistral 渠道支持额度查询")
	}
	plan, err := mistral.ProbeBalance(ctx, s.client(), rec)
	if err != nil {
		return plan, err
	}
	if plan != nil && s.Persist != nil {
		_ = s.Persist(mistral.WithMistralFields(rec, func(fields map[string]any) {
			fields["plan"] = plan.Name
			if plan.HasCredit {
				fields["creditUsd"] = plan.CreditUSD
			} else {
				delete(fields, "creditUsd")
			}
			fields["billingProbedAt"] = s.now().Unix()
		}))
	}
	return plan, err
}

// CatalogueDue reports whether one key's catalogue is stale. A key that has
// never been read is due; a rejected key is not (the read would only earn
// another 401).
func (s *Service) CatalogueDue(acc *pool.Account, now time.Time) bool {
	if acc == nil {
		return false
	}
	rec := acc.Record()
	if !realm.IsMistral(rec.Realm) || !rec.IsEnabled() {
		return false
	}
	if mistral.CredentialOf(rec).Key == "" || mistral.RejectedReason(rec) != "" {
		return false
	}
	at := mistral.ModelsDiscoveredAt(rec)
	if at.IsZero() {
		return true
	}
	return now.Sub(at) >= s.interval()
}

// RollAllowance rolls one key's spend figure over when the allowance period
// moved. Both budgets refresh on the first of the month (UTC), so a key that
// exhausted last month serves again this month without an operator touching it.
//
// It also lifts the 402 park that was set for the old period: that park meant
// "wait for the refresh", and the refresh has happened. A key refused for a
// non-budget reason (401/403) stays parked -- nothing about it is monthly.
func (s *Service) RollAllowance(acc *pool.Account, now time.Time) bool {
	if acc == nil {
		return false
	}
	rec := acc.Record()
	if !realm.IsMistral(rec.Realm) {
		return false
	}
	next, changed := mistral.ResetSpendForMonth(rec, now)
	if !changed {
		return false
	}
	if s.Persist != nil {
		if err := s.Persist(next); err != nil {
			s.logger().Warn("mistral allowance rollover not persisted", "account", acc.UID, "err", err)
			return false
		}
	}
	if s.Pool != nil {
		s.Pool.Update(next.UID, func(r *accounts.Record) { *r = *next })
		if a := s.Pool.Get(next.UID); a != nil {
			a.ReviveBalanceCooldown()
		}
	}
	s.logger().Info("mistral allowance rolled over", "account", acc.UID,
		"scope", mistral.ScopeOfRecord(next))
	return true
}

// Scan runs one pass over the pool: every stale catalogue is refreshed, one key
// at a time. Sequential on purpose -- GET /v1/models is not a bulk API.
func (s *Service) Scan(ctx context.Context) int {
	if s.Pool == nil {
		return 0
	}
	now := s.now()
	n := 0
	for _, acc := range s.Pool.All() {
		if ctx.Err() != nil {
			break
		}
		// Roll the monthly allowance first: a key that came back this month must
		// not stay parked behind the old period's 402.
		s.RollAllowance(acc, now)
		if !s.CatalogueDue(acc, now) {
			continue
		}
		if _, err := s.Discover(ctx, acc); err != nil {
			s.logger().Warn("mistral catalogue refresh failed", "account", acc.UID, "err", err)
			continue
		}
		n++
	}
	return n
}

// Run scans until the context ends.
func (s *Service) Run(ctx context.Context) {
	if s.Pool == nil {
		return
	}
	// First pass soon after start: a restart must not postpone discovery.
	select {
	case <-time.After(45 * time.Second):
	case <-ctx.Done():
		return
	}
	t := time.NewTicker(s.interval() / 4)
	defer t.Stop()
	for {
		s.Scan(ctx)
		select {
		case <-t.C:
		case <-ctx.Done():
			return
		}
	}
}

func (s *Service) persist(rec *accounts.Record) error {
	if s.Persist == nil {
		return nil
	}
	return s.Persist(rec)
}

func (s *Service) lock(uid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy == nil {
		s.busy = map[string]bool{}
	}
	if s.busy[uid] {
		return false
	}
	s.busy[uid] = true
	return true
}

func (s *Service) unlock(uid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.busy, uid)
}
