package pool

import (
	"time"

	"wb2api/internal/realm"
	"wb2api/internal/upstream/mistral"
)

// The mistral channel spends two monthly allowances that both come back on the
// first of the month (UTC). Spending one of them must not park the account: the
// same key may still have room on the other budget, and the pool switches to it
// instead of cooling the channel. Only when both are spent is the channel
// cooled, and then until MistralNextRefresh rather than the usual local 04:00.

// FocusMistralScope narrows a mistral request to one budget after the upstream
// said the preferred one is spent.
//
// It returns the exclusion set for the retry: every account whose scope is not
// scope is excluded, so the next pick draws only from the budget that still has
// room. The caller cools the channel only when MistralScopeExhausted reports
// that budget empty as well.
func (p *Pool) FocusMistralScope(scope string) map[string]struct{} {
	exclude := map[string]struct{}{}
	if p == nil {
		return exclude
	}
	scope = mistral.ScopeName(scope)
	if scope == "" {
		return exclude
	}
	for _, a := range p.snap.Load().byRealm[realm.Mistral] {
		if a == nil {
			continue
		}
		if MistralScope(a.Record()) != scope {
			exclude[a.UID] = struct{}{}
		}
	}
	return exclude
}

// MistralScopeExhausted reports whether a budget holds no usable key at all:
// every key that spends from it is disabled, refused by the upstream, or out of
// allowance. That is the only state in which switching budgets cannot help.
//
// seen tracks "did any key in this scope exist", not "was it enabled": an empty
// scope (no key at all) is reported as exhausted, since nothing there can serve
// and the caller must not retry against it.
func (p *Pool) MistralScopeExhausted(scope string) bool {
	if p == nil {
		return true
	}
	scope = mistral.ScopeName(scope)
	for _, a := range p.snap.Load().byRealm[realm.Mistral] {
		if a == nil {
			continue
		}
		rec := a.Record()
		if MistralScope(rec) != scope || !rec.IsEnabled() {
			continue
		}
		if mistral.RejectedReason(rec) != "" {
			continue
		}
		if left, ok := mistral.RemainingUSD(rec); !ok || left > 0 {
			return false
		}
	}
	return true
}

// MistralOtherScope is the budget to fall back to: the one that is not scope.
func MistralOtherScope(scope string) string {
	if mistral.ScopeName(scope) == mistral.ScopeVibe {
		return mistral.ScopeStudio
	}
	return mistral.ScopeVibe
}

// MistralNextRefresh is when a spent mistral budget comes back: the first
// instant of next month, UTC. Nothing about the allowance changes earlier, so a
// 402 parks the key until then instead of the local 04:00 reset.
func MistralNextRefresh(now time.Time) time.Time {
	u := now.UTC()
	return time.Date(u.Year(), u.Month()+1, 1, 0, 0, 0, 0, time.UTC)
}

// MistralAutoSwitchEnabled reports whether a spent budget falls through to the
// other one. Default true: the panel's switch starts on, because parking the
// whole channel while the other allowance is untouched is never what an
// operator wants.
func (p *Pool) MistralAutoSwitchEnabled() bool {
	return p == nil || p.mistralAutoSwitch.Load() == 0
}

// SetMistralAutoSwitch is the panel's writer for the fallback switch.
func (p *Pool) SetMistralAutoSwitch(on bool) {
	if p == nil {
		return
	}
	if on {
		p.mistralAutoSwitch.Store(0)
		return
	}
	p.mistralAutoSwitch.Store(1)
}
