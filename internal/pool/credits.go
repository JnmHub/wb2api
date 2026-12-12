package pool

import (
	"fmt"
	"math"
	"time"

	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
)

// SoonestExpiringDays is the days until the earliest credit package that still
// has credits left. Packages the upstream never really expires (free plan,
// enterprise quota) are skipped so those accounts do not look permanently
// "about to lapse".
func (a *Account) SoonestExpiringDays() (float64, bool) {
	pkgs, _ := a.Record().Credits["packages"].([]any)
	best, found := 0.0, false
	for _, raw := range pkgs {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if truthy(m["no_expiry"]) || truthy(m["is_expired"]) {
			continue
		}
		if s, _ := m["package_code"].(string); s == "enterprise" {
			continue
		}
		days, ok1 := toNumber(m["days_left"])
		remain, ok2 := toNumber(m["remain"])
		if !ok1 || !ok2 || days < 0 || remain <= 0 {
			continue
		}
		if !found || days < best {
			best, found = days, true
		}
	}
	return best, found
}

func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	}
	if f, ok := toNumber(v); ok {
		return f != 0
	}
	return true
}

// CreditExpiringWithin sums the remaining credits of packages that expire
// within the given number of days (0 when none). Packages without expiry, or
// already expired, are ignored.
func (a *Account) CreditExpiringWithin(days float64) float64 {
	pkgs, _ := a.Record().Credits["packages"].([]any)
	total := 0.0
	for _, raw := range pkgs {
		m, ok := raw.(map[string]any)
		if !ok || truthy(m["no_expiry"]) || truthy(m["is_expired"]) {
			continue
		}
		left, ok1 := toNumber(m["days_left"])
		remain, ok2 := toNumber(m["remain"])
		if !ok1 || !ok2 || left < 0 || left > days || remain <= 0 {
			continue
		}
		total += remain
	}
	return total
}

// CreditRemain is the cached remaining balance (ok=false when never fetched).
func (a *Account) CreditRemain() (float64, bool) {
	return toNumber(a.Record().Credits["remain"])
}

// A Vibe key with overage billing can keep serving after its included month.
func creditExhausted(rec *accounts.Record) bool {
	remain, known := toNumber(rec.Credits["remain"])
	return known && remain <= 0 && !(rec.Realm == realm.MistralVibe && rec.Credits["payg"] == true && rec.Credits["usage_limit"] != true)
}

func (a *Account) VibeExhausted() bool {
	return a.Realm == realm.MistralVibe && creditExhausted(a.Record())
}

// SaveVibeCredits merges a billing response with edits made during the request.
// Publish only after the save succeeds, and only for the same key and account.
func (p *Pool) SaveVibeCredits(a *Account, observed *accounts.Record, credits map[string]any, persist func(*accounts.Record) error) error {
	if p.Get(a.UID) != a {
		return accounts.ErrDeleted
	}
	cur := a.Record()
	if cur.Realm != realm.MistralVibe || cur.AccessToken != observed.AccessToken {
		return accounts.ErrConflict
	}
	// An ACP refusal received during the billing read (or the initial Studio
	// probe) is newer than the response. Wait for the next fresh snapshot.
	if cur != observed && cur.Credits["usage_limit"] == true && observed.Credits["usage_limit"] != true {
		return accounts.ErrConflict
	}
	next := *cur
	next.Credits = credits
	// PostgreSQL persistence calls ApplyChanges, which takes updMu itself.
	if persist != nil {
		if err := persist(&next); err != nil {
			return err
		}
	}
	a.updMu.Lock()
	defer a.updMu.Unlock()
	if p.Get(a.UID) != a {
		return accounts.ErrDeleted
	}
	latest := a.Record()
	if latest.AccessToken != observed.AccessToken || latest.Realm != realm.MistralVibe {
		return accounts.ErrConflict
	}
	// Preserve fields reconciled by the store and runtime flags such as tokenBad.
	if latest != cur {
		next = *latest
		next.Credits = credits
	}
	a.rec.Store(&next)
	a.ReviveBalanceCooldown()
	a.touch()
	return nil
}

// ConsumeCredit subtracts what a finished request actually cost from the cached
// balance, so the reserve guard stays honest between the (slow) credit
// refreshes; the next refresh overwrites the estimate with the real number.
// An unknown balance stays unknown.
func (a *Account) ConsumeCredit(amount float64) {
	if amount <= 0 || a.Realm == realm.MistralVibe {
		return
	}
	a.updMu.Lock()
	defer a.updMu.Unlock()
	cur := a.Record()
	remain, ok := toNumber(cur.Credits["remain"])
	if !ok {
		return
	}
	used, _ := toNumber(cur.Credits["used"])
	size, _ := toNumber(cur.Credits["size"])
	next := *cur
	cr := make(map[string]any, len(cur.Credits)+2)
	for k, v := range cur.Credits {
		cr[k] = v
	}
	remain = math.Max(0, remain-amount)
	used += amount
	cr["remain"] = round2(remain)
	cr["used"] = round2(used)
	if size > 0 {
		cr["remain_percent"] = fmt.Sprintf("%.1f%%", remain/size*100)
		cr["used_percent"] = fmt.Sprintf("%.1f%%", math.Min(used, size)/size*100)
	}
	next.Credits = cr
	a.rec.Store(&next)
	a.touch()
}

// MarkCreditsExhausted zeroes the cached remaining balance once upstream
// explicitly reports that the account has no credits left, returning the
// updated record to persist when the cached value changed.
func (a *Account) MarkCreditsExhausted(now time.Time) *accounts.Record {
	a.updMu.Lock()
	defer a.updMu.Unlock()
	cur := a.Record()
	if creditExhausted(cur) {
		return nil
	}
	next := *cur
	cr := make(map[string]any, len(cur.Credits)+4)
	for k, v := range cur.Credits {
		cr[k] = v
	}
	cr["remain"] = 0.0
	if cur.Realm == realm.MistralVibe {
		cr["usage_limit"] = true
	}
	if total, ok := toNumber(cr["total"]); ok && total > 0 {
		cr["used"] = round2(total)
	} else if size, ok := toNumber(cr["size"]); ok && size > 0 {
		cr["used"] = round2(size)
		cr["remain_percent"] = "0.0%"
		cr["used_percent"] = "100.0%"
	}
	if !now.IsZero() {
		cr["updated_at"] = float64(now.Unix())
	}
	next.Credits = cr
	a.rec.Store(&next)
	a.touch()
	return &next
}

func round2(f float64) float64 { return math.Round(f*100) / 100 }
