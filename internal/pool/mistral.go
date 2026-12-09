package pool

import (
	"fmt"
	"strings"
	"time"

	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
)

// This file holds the mistral channel's scheduling rules. The upstream
// knowledge (URLs, headers, body shape, error codes) lives in
// internal/upstream/mistral; nothing here may reach into the WorkBuddy shaping
// layer.
//
// One Mistral account can hold two keys' worth of budget -- the $300 Vibe
// allowance and the $30 ordinary API allowance -- but a key is a single bearer
// upstream, so the pool keeps one record per key and tags it with a scope. The
// scope decides which budget a request may spend:
//
//	bound "vibe"    -> only the Vibe keys
//	bound "studio"  -> only the Studio keys
//	unbound         -> both, Vibe first (that is where the large allowance sits)
//
// The routing rule lives in EligibleScopes and is applied by the gateway before
// the picker, so the remaining pool policy (weights, cooldowns, affinity) runs
// unchanged.

// MistralKeyUsable reports whether a mistral record may serve a request now:
// the key exists, the upstream has not refused it, and its estimated budget is
// not spent.
func MistralKeyUsable(rec *accounts.Record) bool {
	if rec == nil || !realm.IsMistral(rec.Realm) {
		return false
	}
	if mistral.CredentialOf(rec).Key == "" {
		return false
	}
	if mistral.RejectedReason(rec) != "" {
		return false
	}
	vibe, studio := mistral.DualWalletState(rec)
	if MistralScope(rec) == mistral.ScopeStudio {
		return !studio.Exhausted()
	}
	return !vibe.Exhausted()
}

// MistralScope is the budget a mistral record spends from.
func MistralScope(rec *accounts.Record) string {
	if rec == nil {
		return ""
	}
	return mistral.ScopeOfRecord(rec)
}

// EligibleScopes resolves which scopes one request may draw from.
//
//   - bound is the key's explicit scope (X-Mistral-Scope, ?scope=, or the API
//     key's binding); empty means "let the pool decide".
//   - current is the realm currently selected (mistral when the caller asked
//     for the channel by name); the cutoff rule only matters inside it.
//
// Both allowances are spendable: which one a chat call draws from is decided by
// the outbound body's metadata block (mistral.StampMetadata), so a Vibe-bound
// key really does spend the $300 side. An unbound request prefers Vibe and falls
// through to Studio, which is the order the official client's traffic follows;
// after DirectAPICutoff a third-party client is expected to bill Studio, so the
// order flips. Holdings still gate both branches: a scope with no usable account
// is skipped whatever the order says.
func EligibleScopes(bound string, holdings map[string]bool, now func() time.Time) []string {
	scope := mistral.ScopeName(bound)
	if scope != "" {
		return []string{scope}
	}
	hasVibe, hasStudio := holdings[mistral.ScopeVibe], holdings[mistral.ScopeStudio]
	switch {
	case hasVibe && hasStudio:
		if !now().Before(mistral.DirectAPIStart()) {
			return []string{mistral.ScopeStudio, mistral.ScopeVibe}
		}
		return []string{mistral.ScopeVibe, mistral.ScopeStudio}
	case hasVibe:
		return []string{mistral.ScopeVibe}
	case hasStudio:
		return []string{mistral.ScopeStudio}
	}
	return nil
}

// MistralExclusions builds the picker's exclusion set for one request: every
// mistral account whose scope is not eligible for this request (and every
// account the picker must skip anyway) is named, so the existing selection
// policy runs unchanged over the eligible subset.
//
// preferred is the scope to try first (the head of EligibleScopes); when it
// still has a usable account, later scopes stay excluded, which is what makes a
// pool serve from the $300 allowance before touching the $30 one.
func (p *Pool) MistralExclusions(bound string, now func() time.Time) (preferred string, exclude map[string]struct{}) {
	exclude = map[string]struct{}{}
	if p == nil {
		return "", exclude
	}
	nowFn := now
	if nowFn == nil {
		nowFn = time.Now
	}
	holdings := p.MistralHoldings()
	scopes := EligibleScopes(bound, holdings, nowFn)
	allowed := map[string]bool{}
	for _, s := range scopes {
		allowed[s] = true
	}
	// group the accounts by scope, then re-exclude every scope after the first
	// one that still has a usable account
	usable := map[string]bool{}
	for _, a := range p.snap.Load().byRealm[realm.Mistral] {
		if a == nil {
			continue
		}
		if a.Ready("", nowFn()) {
			usable[MistralScope(a.Record())] = true
		}
	}
	keep := map[string]bool{}
	for _, s := range scopes {
		if usable[s] && len(keep) == 0 {
			keep[s] = true
			preferred = s
		}
	}
	if len(keep) == 0 {
		// nothing is ready: keep every eligible scope so the final error names
		// the real reason (cooldown, exhausted key) instead of "no account".
		for _, s := range scopes {
			keep[s] = true
		}
	}
	for _, a := range p.snap.Load().byRealm[realm.Mistral] {
		if a == nil {
			continue
		}
		scope := MistralScope(a.Record())
		if !allowed[scope] || !keep[scope] {
			exclude[a.UID] = struct{}{}
		}
	}
	return preferred, exclude
}

// MistralHoldings reports which scopes the mistral accounts actually hold.
func (p *Pool) MistralHoldings() map[string]bool {
	out := map[string]bool{}
	if p == nil {
		return out
	}
	for _, a := range p.snap.Load().byRealm[realm.Mistral] {
		if a == nil {
			continue
		}
		rec := a.Record()
		if !rec.IsEnabled() {
			continue
		}
		out[mistral.ScopeOfRecord(rec)] = true
	}
	return out
}

// SaveMistralUpdate changes only the operation's fields on the latest record
// and publishes a re-derived readiness afterwards. It mirrors
// SaveRaccoonUpdate: a concurrent re-import of the same key wins, and the
// caller learns about it through accounts.ErrConflict.
func SaveMistralUpdate(p *Pool, a *Account, observed *accounts.Record, persist func(*accounts.Record) error,
	apply func(*accounts.Record) *accounts.Record) error {
	if a == nil {
		return fmt.Errorf("%w: nil account", accounts.ErrDeleted)
	}
	current := a.Record()
	if current == nil {
		return fmt.Errorf("%w: mistral record gone", accounts.ErrDeleted)
	}
	if observed != nil && mistral.CredentialOf(current).Fingerprint != mistral.CredentialOf(observed).Fingerprint {
		return fmt.Errorf("%w: mistral key replaced", accounts.ErrConflict)
	}
	next := apply(current)
	if next == nil {
		return nil
	}
	if persist != nil {
		if err := persist(next); err != nil {
			return err
		}
	}
	a.updMu.Lock()
	defer a.updMu.Unlock()
	if p != nil && p.Get(a.UID) != a {
		return accounts.ErrDeleted
	}
	a.SetRecord(next)
	return nil
}

// ScopeLabel is the panel-facing name of a scope.
func ScopeLabel(scope string) string {
	switch mistral.ScopeName(scope) {
	case mistral.ScopeVibe:
		return "Vibe $300"
	case mistral.ScopeStudio:
		return "Studio $30"
	}
	return "不限"
}

// ParseScope accepts the panel's spellings and reports a usage error.
func ParseScope(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	scope := mistral.ScopeName(raw)
	if scope == "" {
		return "", fmt.Errorf("scope must be vibe, studio or empty (got %q)", raw)
	}
	return scope, nil
}
