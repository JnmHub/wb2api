package scheduler

import (
	"context"
	"time"

	"wb2api/internal/ops"
	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/upstream/codearts"
)

const (
	creditsTick         = 30 * time.Minute
	batchBalanceTick    = 10 * time.Minute
	batchBalanceStartup = 1 * time.Minute
	batchBalancePerPass = 10
	balanceRecoveryGap  = 30 * time.Minute
	creditsFailedParks  = 6 * time.Hour
)

type codeArtsBalance interface {
	Balance(context.Context, *pool.Account) (codearts.Balance, error)
}

// stalest returns the enabled, credentialed account whose balance is oldest and
// past the TTL (a never-fetched balance counts as infinitely old, so a fresh
// install fills in its accounts before any timed-out one is revisited).
func (s *Scheduler) stalest(ttl time.Duration, now time.Time) *pool.Account {
	var best *pool.Account
	var earliest time.Time
	for _, a := range s.Pool.All() {
		rec := a.Record()
		if !a.Enabled() || rec.AccessToken == "" {
			continue
		}
		if a.Realm != realm.CN && a.Realm != realm.Intl {
			continue
		}
		due := s.balanceDueAt(a, ttl, now)
		if !due.After(now) && (best == nil || due.Before(earliest)) {
			best, earliest = a, due
		}
	}
	return best
}

// A read-only balance check can recover a blocked account even if it has no
// local grant record. Failed reads keep their backoff and queue position.
func (s *Scheduler) balanceDueAt(a *pool.Account, ttl time.Duration, now time.Time) time.Time {
	if remain, known := a.CreditRemain(); (known && remain <= 0) || a.BalanceCooledUntil().After(now) {
		ttl = min(ttl, balanceRecoveryGap)
	}
	s.mu.Lock()
	due := s.parked[a.UID]
	s.mu.Unlock()
	if updated, ok := num(a.Record().Credits["updated_at"]); ok {
		if next := time.Unix(0, int64(updated*1e9)).Add(ttl); next.After(due) {
			due = next
		}
	}
	return due
}

func num(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case int64:
		return float64(t), true
	case int:
		return float64(t), true
	case interface{ Float64() (float64, error) }:
		f, err := t.Float64()
		return f, err == nil
	}
	return 0, false
}

// RefreshCreditsOnce refreshes the single stalest balance past the TTL and
// returns its uid ("" when none was due). One account per tick bounds the
// billing calls at a few dozen a day however large the pool is; a failing
// account is parked for six hours so a broken credential is not retried every
// tick.
func (s *Scheduler) RefreshCreditsOnce(ctx context.Context) string {
	ttl := time.Duration(s.Settings.CreditsRefreshHours() * float64(time.Hour))
	if ttl <= 0 {
		return ""
	}
	now := s.now()
	acc := s.stalest(ttl, now)
	if acc == nil {
		return ""
	}
	res := s.fetchCredits(ctx, acc)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.parked == nil {
		s.parked = map[string]time.Time{}
	}
	if !res.OK {
		s.parked[acc.UID] = now.Add(creditsFailedParks)
		s.credits.LastErr = res.Error
		s.logsAppendLocked("刷新 " + short(acc.UID) + " 积分失败，暂缓六小时: " + res.Error)
		return ""
	}
	s.credits.LastRun, s.credits.LastUID, s.credits.LastErr = now.Format("2006-01-02 15:04:05"), acc.UID, ""
	return acc.UID
}

func (s *Scheduler) fetchCredits(ctx context.Context, acc *pool.Account) ops.Result {
	var err error
	switch {
	case realm.IsRaccoon(acc.Realm):
		_, err = s.Raccoon.Credits(ctx, acc)
	case realm.IsCodeArts(acc.Realm):
		_, err = s.Channel.(codeArtsBalance).Balance(ctx, acc)
	case realm.Family(acc.Realm) == "workbuddy":
		return s.Ops.FetchCredits(ctx, acc)
	case realm.IsCustom(acc.Realm) && s.CustomBalance != nil:
		err = s.CustomBalance(ctx, acc)
	default:
		return ops.Result{Error: "该渠道不支持积分刷新"}
	}
	if err != nil {
		return ops.Result{Error: err.Error()}
	}
	return ops.Result{OK: true}
}

func (s *Scheduler) logsAppendLocked(msg string) {
	s.logs = append(s.logs, s.now().Format("2006-01-02 15:04:05")+" "+msg)
	if len(s.logs) > 60 {
		s.logs = s.logs[len(s.logs)-60:]
	}
}

// RefreshCustomBalances refreshes up to maxAccounts overdue custom-channel
// accounts (oldest/never-fetched first) using the same credits_refresh_hours
// TTL, without competing with WorkBuddy's conservative 1-per-30m slot.
func (s *Scheduler) RefreshCustomBalances(ctx context.Context, maxAccounts int) int {
	if s.CustomBalance == nil {
		return 0
	}
	return s.refreshBalanceBatch(ctx, maxAccounts, realm.IsCustom, creditsFailedParks)
}

func (s *Scheduler) refreshCodeArtsBalances(ctx context.Context, maxAccounts int) int {
	if _, ok := s.Channel.(codeArtsBalance); !ok {
		return 0
	}
	return s.refreshBalanceBatch(ctx, maxAccounts, realm.IsCodeArts, balanceRecoveryGap)
}

func (s *Scheduler) refreshBalanceBatch(ctx context.Context, maxAccounts int, matches func(string) bool, failureDelay time.Duration) int {
	if maxAccounts <= 0 {
		return 0
	}
	ttl := time.Duration(s.Settings.CreditsRefreshHours() * float64(time.Hour))
	if ttl <= 0 {
		return 0
	}
	now := s.now()
	type cand struct {
		acc *pool.Account
		due time.Time
	}
	var overdue []cand
	for _, a := range s.Pool.All() {
		if a == nil || !matches(a.Realm) || !a.Enabled() {
			continue
		}
		rec := a.Record()
		if realm.IsCodeArts(a.Realm) {
			if !s.codeArtsTaskAllowed(a, now) || rec.CodeArtsNeedsLogin() {
				continue
			}
			if !rec.CodeArtsAccessUsable(now) && (rec.RefreshToken == "" || rec.CodeArtsAuthState().RetryAt.After(now)) {
				continue
			}
		} else if rec.AccessToken == "" || (realm.IsRaccoon(a.Realm) && rec.RaccoonNeedsLogin()) {
			continue
		}
		due := s.balanceDueAt(a, ttl, now)
		if now.Before(due) {
			continue
		}
		overdue = append(overdue, cand{acc: a, due: due})
	}
	if len(overdue) == 0 {
		return 0
	}
	// Refresh oldest / never-fetched first (simple selection up to maxAccounts).
	for i := 0; i < len(overdue) && i < maxAccounts; i++ {
		best := i
		for j := i + 1; j < len(overdue); j++ {
			if overdue[j].due.Before(overdue[best].due) {
				best = j
			}
		}
		overdue[i], overdue[best] = overdue[best], overdue[i]
	}
	if len(overdue) > maxAccounts {
		overdue = overdue[:maxAccounts]
	}
	refreshed := 0
	for i, c := range overdue {
		if ctx.Err() != nil || !s.isLeader() {
			break
		}
		if i > 0 {
			select {
			case <-ctx.Done():
				return refreshed
			case <-time.After(300 * time.Millisecond):
			}
		}
		if !c.acc.Enabled() || s.Pool.Get(c.acc.UID) != c.acc {
			continue
		}
		res := s.fetchCredits(ctx, c.acc)
		s.mu.Lock()
		if s.parked == nil {
			s.parked = map[string]time.Time{}
		}
		if !res.OK {
			s.parked[c.acc.UID] = s.now().Add(failureDelay)
			s.credits.LastErr = res.Error
			s.logsAppendLocked("刷新 " + c.acc.Realm + " " + short(c.acc.UID) + " 余额失败: " + res.Error)
		} else {
			delete(s.parked, c.acc.UID)
			s.credits.LastRun, s.credits.LastUID, s.credits.LastErr = now.Format("2006-01-02 15:04:05"), c.acc.UID, ""
			refreshed++
		}
		s.mu.Unlock()
	}
	return refreshed
}

// RunCredits keeps the slow WorkBuddy slot and the separate batch budgets.
func (s *Scheduler) RunCredits(ctx context.Context) {
	t := time.NewTicker(creditsTick)
	defer t.Stop()
	ct := time.NewTicker(batchBalanceTick)
	defer ct.Stop()
	startup := time.NewTimer(batchBalanceStartup)
	defer startup.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-startup.C:
		case <-ct.C:
		case <-t.C:
			if s.isLeader() {
				s.RefreshCreditsOnce(ctx)
			}
			continue
		}
		if s.isLeader() {
			s.refreshCodeArtsBalances(ctx, batchBalancePerPass)
			if s.Raccoon != nil {
				s.refreshBalanceBatch(ctx, batchBalancePerPass, realm.IsRaccoon, balanceRecoveryGap)
			}
			s.RefreshCustomBalances(ctx, batchBalancePerPass)
		}
	}
}
