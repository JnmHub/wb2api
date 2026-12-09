package pool

import (
	"sort"
	"strings"
	"time"

	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
)

// OnChange registers fn to be told (with the account uid) whenever an account's
// state changes. fn is called synchronously from the mutating goroutine, so it
// must be cheap and non-blocking (the event bus only marks the uid dirty).
func (p *Pool) OnChange(fn func(uid string)) {
	if fn == nil {
		p.notify.Store(nil)
		return
	}
	p.notify.Store(&fn)
}

func (a *Account) touch() {
	if p := a.owner.Load(); p != nil {
		if fn := p.notify.Load(); fn != nil {
			(*fn)(a.UID)
		}
	}
}

// Add puts a new account into the pool (copy-on-write) and returns it. An
// existing account with the same uid is replaced.
func (p *Pool) Add(rec *accounts.Record) *Account {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	cur := p.snap.Load()
	a := NewAccount(rec)
	list := make([]*Account, 0, len(cur.all)+1)
	replaced := false
	for _, x := range cur.all {
		if x.UID == rec.UID {
			// A request/affinity snapshot may still hold the replaced pointer.
			x.enabled.Store(false)
			list = append(list, a)
			replaced = true
		} else {
			list = append(list, x)
		}
	}
	if !replaced {
		list = append(list, a)
	}
	p.replaceLocked(list)
	a.touch()
	return a
}

// AddBatch inserts or replaces multiple accounts in a single copy-on-write
// snapshot swap (O(N) instead of O(N^2) for bulk imports).
func (p *Pool) AddBatch(recs []*accounts.Record) {
	if len(recs) == 0 {
		return
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	cur := p.snap.Load()
	byUID := make(map[string]*Account, len(recs))
	order := make([]*Account, 0, len(recs))
	for _, rec := range recs {
		if rec == nil || rec.UID == "" {
			continue
		}
		a := NewAccount(rec)
		byUID[rec.UID] = a
		order = append(order, a)
	}
	if len(byUID) == 0 {
		return
	}
	list := make([]*Account, 0, len(cur.all)+len(byUID))
	seen := make(map[string]bool, len(byUID))
	for _, x := range cur.all {
		if repl, ok := byUID[x.UID]; ok {
			x.enabled.Store(false)
			list = append(list, repl)
			seen[x.UID] = true
		} else {
			list = append(list, x)
		}
	}
	for _, a := range order {
		if !seen[a.UID] {
			seen[a.UID] = true
			list = append(list, a)
		}
	}
	p.replaceLocked(list)
	if fn := p.notify.Load(); fn != nil {
		for uid := range byUID {
			(*fn)(uid)
		}
	}
}

// RemoveBatch removes multiple accounts in one snapshot swap.
func (p *Pool) RemoveBatch(uids []string) int {
	if len(uids) == 0 {
		return 0
	}
	drop := make(map[string]bool, len(uids))
	for _, u := range uids {
		if u != "" {
			drop[u] = true
		}
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	cur := p.snap.Load()
	list := make([]*Account, 0, len(cur.all))
	removed := make([]string, 0, len(drop))
	for _, x := range cur.all {
		if drop[x.UID] {
			x.enabled.Store(false)
			removed = append(removed, x.UID)
			continue
		}
		list = append(list, x)
	}
	if len(removed) == 0 {
		return 0
	}
	p.replaceLocked(list)
	if fn := p.notify.Load(); fn != nil {
		for _, uid := range removed {
			(*fn)(uid)
		}
	}
	return len(removed)
}

// Remove drops an account from the pool; reports whether it existed.
func (p *Pool) Remove(uid string) bool {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	cur := p.snap.Load()
	list := make([]*Account, 0, len(cur.all))
	found := false
	for _, x := range cur.all {
		if x.UID == uid {
			// Removing membership alone does not revoke already-held pointers.
			x.enabled.Store(false)
			found = true
			continue
		}
		list = append(list, x)
	}
	if !found {
		return false
	}
	p.replaceLocked(list)
	if fn := p.notify.Load(); fn != nil {
		(*fn)(uid)
	}
	return true
}

// Update applies mutate to a copy of the account's record, installs it and
// returns the new record for persistence. ok is false for an unknown uid.
func (p *Pool) Update(uid string, mutate func(*accounts.Record)) (rec *accounts.Record, ok bool) {
	return p.UpdateIf(uid, func(next *accounts.Record) bool {
		mutate(next)
		return true
	})
}

// UpdateIf atomically applies a change only if mutate accepts the current
// account. Its record argument is a shallow copy.
func (p *Pool) UpdateIf(uid string, mutate func(*accounts.Record) bool) (rec *accounts.Record, ok bool) {
	a := p.Get(uid)
	if a == nil {
		return nil, false
	}
	a.updMu.Lock()
	defer a.updMu.Unlock()
	next := *a.Record()
	if !mutate(&next) {
		return nil, false
	}
	a.SetRecord(&next)
	return &next, true
}

// Enabled reports the enabled flag.
func (a *Account) Enabled() bool { return a.enabled.Load() }

// TokenBad reports that the credential needs a re-login.
func (a *Account) TokenBad() bool {
	if realm.IsCodeArts(a.Realm) {
		rec := a.Record()
		return rec.CodeArtsNeedsLogin() || (rec.RefreshToken == "" && !rec.CodeArtsAccessUsable(time.Now()))
	}
	if realm.IsRaccoon(a.Realm) {
		return a.tokenBad.Load() || a.Record().RaccoonNeedsLogin()
	}
	return a.tokenBad.Load()
}

// ExpiresAt returns the token expiry (unix seconds, 0 = unknown).
func (a *Account) ExpiresAt() int64 { return a.expiresAt.Load() }

// CooldownUntil returns the end of the account-wide cooldown (zero = none).
func (a *Account) CooldownUntil() time.Time {
	ns := a.cooldownTo.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

// ModelCooldown is one active per-model cooldown.
type ModelCooldown struct {
	Model string
	Until time.Time
	// Reason explains why the window is running: "soft" (per-model 429),
	// "cap" (upstream 6004 quota clock), "entitlement" (11158: the account
	// does not own the model) or "manual". Empty for windows persisted by
	// versions that did not record it.
	Reason string
}

// ModelBlocked reports whether this model cannot be dispatched to the account
// right now, either through its own soft window or an upstream quota clock.
func (a *Account) ModelBlocked(model string, now time.Time) bool {
	model = a.modelKey(model)
	if model == "" {
		return false
	}
	a.mu.Lock()
	until := a.modelCool[model]
	capEnd := a.capUntilLocked(model, now)
	a.mu.Unlock()
	return until > now.UnixNano() || capEnd.After(now)
}

// ModelCoolUntil is the moment this account may serve model again: the later
// of the per-model window and a persisted quota window. Zero means the account
// is not blocked for that model.
func (a *Account) ModelCoolUntil(model string, now time.Time) time.Time {
	model = a.modelKey(model)
	if model == "" {
		return time.Time{}
	}
	a.mu.Lock()
	end := a.modelCool[model]
	capEnd := a.capUntilLocked(model, now)
	a.mu.Unlock()
	out := time.Unix(0, end)
	if capEnd.After(out) {
		out = capEnd
	}
	if !out.After(now) {
		return time.Time{}
	}
	return out
}

// HasModelCooldown reports whether any model on this account is still in its// cooldown window. Unlike ModelCooldowns it does not allocate or sort; list and
// summary endpoints call it once per account.
func (a *Account) HasModelCooldown(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	ns := now.UnixNano()
	for _, until := range a.modelCool {
		if until > ns {
			return true
		}
	}
	return false
}

// ModelCooldowns lists the cooldowns still running at now, soonest first.
func (a *Account) ModelCooldowns(now time.Time) []ModelCooldown {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []ModelCooldown
	for m, ns := range a.modelCool {
		if ns > now.UnixNano() {
			out = append(out, ModelCooldown{m, time.Unix(0, ns), a.modelWhy[m]})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Until.Equal(out[j].Until) {
			return out[i].Until.Before(out[j].Until)
		}
		return out[i].Model < out[j].Model
	})
	return out
}

// Status is the single coarse state shown in lists and used for filtering.
type Status string

// Account statuses, in the priority order used by State.
const (
	StatusDisabled   Status = "disabled"
	StatusNeedLogin  Status = "need_login"
	StatusRestricted Status = "restricted"
	StatusCooling    Status = "cooling"
	StatusExpiring   Status = "expiring" // token about to expire; the refresher is on it
	StatusNoCredit   Status = "no_credit"
	StatusReady      Status = "ready"
)

// State classifies the account at now (model-independent).
func (a *Account) State(now time.Time) Status {
	rec := a.Record()
	codeArts := realm.IsCodeArts(a.Realm)
	raccoon := realm.IsRaccoon(a.Realm)
	switch {
	case !a.enabled.Load():
		return StatusDisabled
	case realm.IsMistral(a.Realm) && mistral.AuthRestricted(rec):
		return StatusRestricted
	case codeArts && (rec.CodeArtsNeedsLogin() || (rec.RefreshToken == "" && !rec.CodeArtsAccessUsable(now))):
		return StatusNeedLogin
	case raccoon && (rec.RaccoonNeedsLogin() || (rec.RefreshToken == "" && !rec.RaccoonAccessUsable(now))):
		return StatusNeedLogin
	case !codeArts && !raccoon && (a.tokenBad.Load() || rec.AccessToken == ""):
		return StatusNeedLogin
	}
	if codeArts && (a.CodeArtsAccessRejected() || !rec.CodeArtsAccessUsable(now)) {
		return StatusExpiring
	}
	if raccoon && !rec.RaccoonAccessUsable(now) {
		return StatusExpiring
	}
	ns := now.UnixNano()
	remain, creditKnown := a.CreditRemain()
	switch {
	case a.restrictedTo.Load() > ns:
		return StatusRestricted
	case realm.IsMistral(a.Realm) && !mistral.HasAnyBudget(rec):
		return StatusCooling
	case creditKnown && remain <= 0:
		return StatusNoCredit
	case a.cooldownTo.Load() > ns || a.breakerTo.Load() > ns || a.degradeTo.Load() > ns || a.balanceTo.Load() > ns:
		return StatusCooling
	}
	if exp := a.expiresAt.Load(); !raccoon && exp != 0 && exp-now.Unix() <= 120 {
		return StatusExpiring
	}
	return StatusReady
}

// ClearCooldowns lifts every local timer that keeps an account out of service:
// the soft-limit cooldown, the per-model windows, the 5xx breaker/degrade
// timers and the "parked until the daily reset" balance timer (402 and the 429
// exhausted-quota verdict). An operator pressing "clear cooling" means "make
// this account selectable again", so a partially cleared account would be a
// trap. A risk-control restriction is only lifted when includeRestriction is
// set (an operator who knows it was resolved); the updated record is then
// returned for persistence.
func (a *Account) ClearCooldowns(includeRestriction bool) *accounts.Record {
	a.cooldownTo.Store(0)
	a.breakerTo.Store(0)
	a.degradeTo.Store(0)
	a.balanceTo.Store(0)
	a.mu.Lock()
	a.modelCool = nil
	a.modelWhy = nil
	a.g.lastError, a.g.lastErrorDetail = "", ""
	a.mu.Unlock()
	var rec *accounts.Record
	current := a.Record()
	if includeRestriction && (a.restrictedTo.Load() != 0 || (realm.IsMistral(a.Realm) && mistral.AuthRestricted(current))) {
		a.restrictedTo.Store(0)
		next := *current
		if realm.IsMistral(a.Realm) && mistral.AuthRestricted(current) {
			next = *mistral.WithRejection(current, "", time.Now())
		}
		next.RestrictedUntil = 0
		a.rec.Store(&next)
		rec = &next
	}
	a.touch()
	return rec
}

// FindUnique resolves a pinned-route ref to exactly one account: an exact uid,
// else a unique nickname, else a unique uid prefix. A tier with more than one
// match is ambiguous and reported as such — it never guesses. why is "" on
// success, else "was not found" / "is ambiguous".
func (p *Pool) FindUnique(ref string) (a *Account, why string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, "was not found"
	}
	all := p.snap.Load().all
	tiers := []func(*Account) bool{
		func(x *Account) bool { return x.UID == ref },
		func(x *Account) bool { return strings.TrimSpace(x.Record().Nickname) == ref },
		func(x *Account) bool { return strings.HasPrefix(x.UID, ref) },
	}
	for _, match := range tiers {
		var hits []*Account
		for _, x := range all {
			if match(x) {
				hits = append(hits, x)
			}
		}
		switch len(hits) {
		case 1:
			return hits[0], ""
		case 0:
		default:
			return nil, "is ambiguous"
		}
	}
	return nil, "was not found"
}

// ModelDisabled reports whether the operator denied this model on the account.
func (a *Account) ModelDisabled(model string) bool {
	model = a.modelKey(strings.ToLower(strings.TrimSpace(model)))
	a.mu.Lock()
	defer a.mu.Unlock()
	return model != "" && a.disabledMd[model]
}
