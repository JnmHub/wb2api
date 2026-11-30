package scheduler

import (
	"context"
	"math"
	"time"

	"wb2api/internal/ops"
	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/upstream/codearts"
)

const (
	creditsTick          = 30 * time.Minute
	customBalanceTick    = 10 * time.Minute
	customBalanceStartup = 1 * time.Minute
	customBalancePerPass = 10
	creditsFailedParks   = 6 * time.Hour
)

type codeArtsBalance interface {
	Balance(context.Context, *pool.Account) (codearts.Balance, error)
}

// stalest returns the enabled, credentialed account whose balance is oldest and
// past the TTL (a never-fetched balance counts as infinitely old, so a fresh
// install fills in its accounts before any timed-out one is revisited).
func (s *Scheduler) stalest(ttl time.Duration, now time.Time) *pool.Account {
	var best *pool.Account
	bestAge := -1.0
	for _, a := range s.Pool.All() {
		rec := a.Record()
		if !a.Enabled() || rec.AccessToken == "" {
			continue
		}
		switch {
		case realm.IsRaccoon(a.Realm):
			if s.Raccoon == nil || rec.RaccoonNeedsLogin() {
				continue
			}
		case realm.IsCodeArts(a.Realm):
			if _, ok := s.Channel.(codeArtsBalance); !ok || rec.CodeArtsNeedsLogin() {
				continue
			}
		case realm.Family(a.Realm) == "workbuddy":
			// WorkBuddy intl/cn accounts use the billing balance endpoint.
		default:
			// Mistral and custom channels are excluded from WorkBuddy's
			// single-account-per-30m risk-control slot; custom channels run on
			// their own independent RefreshCustomBalances loop below.
			continue
		}
		s.mu.Lock()
		parked := s.parked[a.UID].After(now)
		s.mu.Unlock()
		if parked {
			continue
		}
		age := math.Inf(1)
		if t, ok := rec.Credits["updated_at"]; ok {
			if f, ok := num(t); ok {
				age = float64(now.UnixNano())/1e9 - f
			}
		}
		if age < ttl.Seconds() {
			continue
		}
		if best == nil || age > bestAge {
			best, bestAge = a, age
		}
	}
	return best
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
	if s.CustomBalance == nil || maxAccounts <= 0 {
		return 0
	}
	ttl := time.Duration(s.Settings.CreditsRefreshHours() * float64(time.Hour))
	if ttl <= 0 {
		return 0
	}
	now := s.now()
	type cand struct {
		acc *pool.Account
		age float64
	}
	var overdue []cand
	for _, a := range s.Pool.All() {
		if a == nil || !realm.IsCustom(a.Realm) {
			continue
		}
		rec := a.Record()
		if !a.Enabled() || rec.AccessToken == "" {
			continue
		}
		s.mu.Lock()
		parked := s.parked[a.UID].After(now)
		s.mu.Unlock()
		if parked {
			continue
		}
		age := math.Inf(1)
		if t, ok := rec.Credits["updated_at"]; ok {
			if f, ok := num(t); ok {
				age = float64(now.UnixNano())/1e9 - f
			}
		}
		if age < ttl.Seconds() {
			continue
		}
		overdue = append(overdue, cand{acc: a, age: age})
	}
	if len(overdue) == 0 {
		return 0
	}
	// Refresh oldest / never-fetched first (simple selection up to maxAccounts).
	for i := 0; i < len(overdue) && i < maxAccounts; i++ {
		best := i
		for j := i + 1; j < len(overdue); j++ {
			if overdue[j].age > overdue[best].age {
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
		if ctx.Err() != nil {
			break
		}
		if i > 0 {
			select {
			case <-ctx.Done():
				return refreshed
			case <-time.After(300 * time.Millisecond):
			}
		}
		err := s.CustomBalance(ctx, c.acc)
		s.mu.Lock()
		if s.parked == nil {
			s.parked = map[string]time.Time{}
		}
		if err != nil {
			s.parked[c.acc.UID] = now.Add(creditsFailedParks)
			s.credits.LastErr = err.Error()
			s.logsAppendLocked("刷新自定义渠道 " + short(c.acc.UID) + " 余额失败，暂缓六小时: " + err.Error())
		} else {
			s.credits.LastRun, s.credits.LastUID, s.credits.LastErr = now.Format("2006-01-02 15:04:05"), c.acc.UID, ""
			refreshed++
		}
		s.mu.Unlock()
	}
	return refreshed
}

// RunCredits is the background balance refresher loop. Built-in channels run on
// a conservative 30-minute single-account cadence; custom channels run on an
// independent 10-minute batch cadence (plus an initial sweep 1 minute after boot).
func (s *Scheduler) RunCredits(ctx context.Context) {
	t := time.NewTicker(creditsTick)
	defer t.Stop()
	ct := time.NewTicker(customBalanceTick)
	defer ct.Stop()
	startup := time.NewTimer(customBalanceStartup)
	defer startup.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-startup.C:
			if s.isLeader() {
				s.RefreshCustomBalances(ctx, customBalancePerPass)
			}
		case <-ct.C:
			if s.isLeader() {
				s.RefreshCustomBalances(ctx, customBalancePerPass)
			}
		case <-t.C:
			if s.isLeader() {
				s.RefreshCreditsOnce(ctx)
			}
		}
	}
}
