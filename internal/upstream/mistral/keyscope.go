package mistral

import (
	"context"
	"strings"

	"wb2api/internal/store/accounts"
)

// This file answers the two questions the panel asks before it stores a key:
// which budget will this key spend, and what should the account be called when
// the operator gives no name.
//
// Both answers are guesses, because an opaque API key carries no identity. The
// panel therefore writes whatever ScopeOfRecord resolves into the record, and
// the upstream's own answer (subscription / a 402) corrects it later.

// ScopeOfKey guesses the budget a key belongs to from the key's prefix.
//
// Measured on the live upstream (2026-11-29): a Vibe key and an ordinary API
// key are both plain \"mstrl_...\" strings with no scope segment, so the prefix
// alone cannot tell them apart. The rule is therefore conservative:
//
//	a key carrying \"vibe\" in its payload  -> Vibe ($300)
//	everything else                        -> Studio ($30)
//
// which matches the importer's face-value rule (>= 100 USD means Vibe). An
// operator who knows better sets the scope explicitly in the add form, and the
// panel always shows which budget the key is spending.
func ScopeOfKey(key string) string {
	if strings.Contains(strings.ToLower(StripBearer(key)), "vibe") {
		return ScopeVibe
	}
	return ScopeStudio
}

// KeyLabel is the default nickname of an un-named key: its fingerprint, which
// is stable across re-imports and never reveals the secret.
func KeyLabel(key string) string {
	fp := Fingerprint(key)
	if len(fp) > 8 {
		fp = fp[:8]
	}
	if fp == "" {
		return "mistral"
	}
	return "mistral-" + fp
}

// ProbeScope asks the upstream which plan a key is on and maps it onto a
// budget. err is returned for the caller to log; ok=false means the answer was
// inconclusive and the prefix guess stands.
func ProbeScope(ctx context.Context, client *Client, key string) (scope string, plan *Plan, err error) {
	if client == nil {
		client = New(nil)
	}
	plan, err = client.Subscription(ctx, StripBearer(key))
	if err != nil {
		return "", nil, err
	}
	if plan == nil {
		return "", nil, nil
	}
	return ScopeName(plan.Name), plan, nil
}

// ScopeLabel is the operator-facing name of a budget. The pool and the panel
// both print it, so it lives here rather than in either of them.
func ScopeLabel(scope string) string {
	switch ScopeName(scope) {
	case ScopeVibe:
		return "Vibe $300"
	case ScopeStudio:
		return "直连 $30"
	}
	return "未绑定额度"
}

// FaceFor is the monthly allowance of one scope, in USD.
func FaceFor(scope string) float64 {
	if ScopeName(scope) == ScopeVibe {
		return float64(DefaultFaceVibe)
	}
	return float64(DefaultFaceStudio)
}

// AdoptKey stores key in rec with the given scope and face value, defaulting
// the face value to the scope's allowance. It is the single write path the
// panel uses so a record never ends up with a scope but no budget.
func AdoptKey(rec *accounts.Record, key, scope string, faceUSD float64) *accounts.Record {
	scope = ScopeName(scope)
	if scope == "" {
		scope = ScopeOfKey(key)
	}
	if faceUSD <= 0 {
		faceUSD = FaceFor(scope)
	}
	return ApplyKey(rec, key, scope, faceUSD)
}
