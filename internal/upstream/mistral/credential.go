package mistral

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"wb2api/internal/jsonx"
	"wb2api/internal/store/accounts"
)

// KeyCredential is one key's redacted view of the stored secret.
type KeyCredential struct {
	// Key is the bearer sent upstream. It is never logged and never persisted
	// outside the account record.
	Key string
	// Scope is the budget the key spends from: ScopeVibe or ScopeStudio.
	Scope string
	// FaceUSD is the monthly allowance of that budget.
	FaceUSD float64
	// Account is the operator's label (the e-mail that owns the key).
	Account string
	// Memo is a free note.
	Memo string
	// Fingerprint identifies the key without exposing it.
	Fingerprint string
}

// CredentialOf assembles the credential of one account record. The key lives in
// the record's AccessToken (every channel keeps its secret there so the pool's
// readiness checks work unchanged); the rest lives in Extra["mistral"].
func CredentialOf(rec *accounts.Record) KeyCredential {
	if rec == nil {
		return KeyCredential{}
	}
	fields := MistralFields(rec)
	key := StripBearer(rec.AccessToken)
	if key == "" {
		key = StripBearer(MistralStringOf(fields, "apiKey", "api_key", "key", "token"))
	}
	cred := KeyCredential{
		Key:         key,
		Scope:       ScopeOfRecord(rec),
		FaceUSD:     FaceUSDOf(rec),
		Account:     MistralStringOf(fields, "account", "email"),
		Memo:        MistralStringOf(fields, "memo", "note"),
		Fingerprint: Fingerprint(key),
	}
	return cred
}

// MistralFields returns the stored mistral metadata: either nested under
// Extra["mistral"] (what the importer writes) or flat in Extra (hand-written
// files). Both layouts read the same way.
func MistralFields(rec *accounts.Record) map[string]any {
	if rec == nil {
		return nil
	}
	if nested, ok := rec.Extra[ExtraKey].(map[string]any); ok {
		return nested
	}
	return rec.Extra
}

// MistralStringOf reads the first non-empty string among names.
func MistralStringOf(m map[string]any, names ...string) string {
	for _, name := range names {
		if v, ok := m[name].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func mistralFloatOf(m map[string]any, names ...string) (float64, bool) {
	for _, name := range names {
		if f, ok := floatValue(m[name]); ok {
			return f, true
		}
	}
	return 0, false
}

// ScopeOfRecord resolves the budget a key spends from. An explicit \"scope\" or
// \"kind\" wins; otherwise the face value decides (>= 100 USD is a Vibe key),
// exactly like the upstream plugin's keyKindOf.
func ScopeOfRecord(rec *accounts.Record) string {
	fields := MistralFields(rec)
	if s := ScopeName(MistralStringOf(fields, "scope", "kind")); s != "" {
		return s
	}
	face, ok := mistralFloatOf(fields, "faceUsd", "face_usd", "face")
	if ok {
		if face >= 100 {
			return ScopeVibe
		}
		return ScopeStudio
	}
	return ScopeStudio
}

// FaceUSDOf resolves the monthly allowance of the key's budget.
func FaceUSDOf(rec *accounts.Record) float64 {
	fields := MistralFields(rec)
	scope := ScopeOfRecord(rec)
	if face, ok := mistralFloatOf(fields, "faceUsd", "face_usd", "face"); ok && face > 0 {
		// Heal records whose scope was switched by older builds that updated
		// "scope" without updating "faceUsd" (leaving e.g. scope="vibe" with
		// the default Studio $30 allowance, or scope="studio" with Vibe $300).
		if scope == ScopeVibe && face == DefaultFaceStudio {
			return DefaultFaceVibe
		}
		if scope == ScopeStudio && face == DefaultFaceVibe {
			return DefaultFaceStudio
		}
		return face
	}
	if scope == ScopeVibe {
		return DefaultFaceVibe
	}
	return DefaultFaceStudio
}

// WithMistralFields changes only the metadata namespace and preserves the
// existing nested or flat layout.
func WithMistralFields(rec *accounts.Record, change func(map[string]any)) *accounts.Record {
	if rec == nil {
		return nil
	}
	next := *rec
	nextFields := make(map[string]any, len(rec.Extra))
	for k, v := range rec.Extra {
		nextFields[k] = v
	}
	next.Extra = nextFields
	if nested, ok := rec.Extra[ExtraKey].(map[string]any); ok {
		fields := make(map[string]any, len(nested))
		for k, v := range nested {
			fields[k] = v
		}
		change(fields)
		next.Extra[ExtraKey] = fields
	} else {
		change(next.Extra)
	}
	return &next
}

// ApplyKey returns a copy of rec carrying the given key, its scope and the
// running spend figures the panel shows.
func ApplyKey(rec *accounts.Record, key, scope string, faceUSD float64) *accounts.Record {
	if rec == nil {
		return nil
	}
	next := *rec
	next.AccessToken = StripBearer(key)
	if scope == "" {
		scope = ScopeStudio
	}
	return WithMistralFields(&next, func(fields map[string]any) {
		fields["apiKey"] = next.AccessToken
		fields["scope"] = scope
		fields["faceUsd"] = faceUSD
	})
}

// UsageRecord is the local spend figure of one key: the only exact budget
// signal upstream is a 402, so everything else is estimated from tokens and a
// price table.
type UsageRecord struct {
	SpentUSD float64
	Tokens   Usage
	Requests int64
	LastUsed time.Time
	// Unpriced marks a model with no rate: its tokens are counted but its
	// cost is not invented.
	Unpriced bool
	// Models keeps per-model buckets so a key's spend stays attributable after
	// the fact (one blended rate cannot separate a cheap cache-heavy model from
	// an expensive one).
	Models map[string]UsageRecord
}

// ReadUsage reads the persisted spend figure of a record.
func ReadUsage(rec *accounts.Record) UsageRecord {
	fields := MistralFields(rec)
	out := UsageRecord{Models: map[string]UsageRecord{}}
	if f, ok := mistralFloatOf(fields, "usedUsd", "used_usd"); ok {
		out.SpentUSD = f
	}
	if f, ok := mistralFloatOf(fields, "lastUsedAt", "last_used_at"); ok && f > 0 {
		out.LastUsed = time.Unix(int64(f), 0)
	}
	if n, ok := intValue(fields["requests"]); ok {
		out.Requests = n
	}
	if b, ok := fields["unpriced"].(bool); ok {
		out.Unpriced = b
	}
	if tokens, ok := fields["tokens"].(map[string]any); ok {
		out.Tokens.Input, _ = intValue(tokens["input"])
		out.Tokens.Output, _ = intValue(tokens["output"])
		out.Tokens.Cached, _ = intValue(tokens["cached"])
	}
	if models, ok := fields["models"].(map[string]any); ok {
		for id, raw := range models {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			bucket := UsageRecord{Models: map[string]UsageRecord{}}
			bucket.Tokens.Input, _ = intValue(m["input"])
			bucket.Tokens.Output, _ = intValue(m["output"])
			bucket.Tokens.Cached, _ = intValue(m["cached"])
			bucket.Requests, _ = intValue(m["requests"])
			bucket.SpentUSD, _ = floatValue(m["usd"])
			out.Models[id] = bucket
		}
	}
	return out
}

// WithUsage returns a copy of rec carrying an updated spend figure.
func WithUsage(rec *accounts.Record, u UsageRecord) *accounts.Record {
	if rec == nil {
		return nil
	}
	models := make(map[string]any, len(u.Models))
	for id, b := range u.Models {
		models[id] = map[string]any{
			"input": b.Tokens.Input, "output": b.Tokens.Output, "cached": b.Tokens.Cached,
			"requests": b.Requests, "usd": round8(b.SpentUSD),
		}
	}
	return WithMistralFields(rec, func(fields map[string]any) {
		fields["usedUsd"] = round8(u.SpentUSD)
		fields["requests"] = u.Requests
		fields["unpriced"] = u.Unpriced
		fields["tokens"] = map[string]any{
			"input": u.Tokens.Input, "output": u.Tokens.Output, "cached": u.Tokens.Cached,
		}
		fields["models"] = models
		if !u.LastUsed.IsZero() {
			fields["lastUsedAt"] = u.LastUsed.Unix()
		}
		// The spend figure belongs to one allowance period, and the periods are
		// calendar months (UTC). Without this stamp a key that hit its cap in
		// June would stay parked in July, which is the bug this stamp exists to
		// prevent: ResetSpendForMonth rolls the figure over.
		if !u.LastUsed.IsZero() {
			fields["usageMonth"] = u.LastUsed.UTC().Format("2006-01")
		}
	})
}

// UsageMonth is the allowance period the stored spend figure belongs to
// ("2026-11"), empty when the record never recorded one.
func UsageMonth(rec *accounts.Record) string {
	return MistralStringOf(MistralFields(rec), "usageMonth")
}

// ResetSpendForMonth rolls a spend figure over when the calendar month moved.
//
// Both of this channel's budgets refresh on the first of the month (UTC), so a
// figure stamped with an older month is not spend against the current
// allowance: it is history. Dropping it is what lets a key that exhausted
// November serve again in December without an operator clearing the cooldown by
// hand. A record with no stamp (written before this field existed) keeps its
// figure until the next call stamps it.
func ResetSpendForMonth(rec *accounts.Record, now time.Time) (*accounts.Record, bool) {
	if rec == nil {
		return rec, false
	}
	stamp := UsageMonth(rec)
	if stamp == "" {
		return rec, false
	}
	current := now.UTC().Format("2006-01")
	if stamp >= current {
		return rec, false
	}
	// Keep the per-model token totals: the operator paid for those tokens and
	// the usage ledger is the place that attributes them. Only the allowance
	// counters go back to zero.
	next := WithMistralFields(rec, func(fields map[string]any) {
		fields["usedUsd"] = 0.0
		fields["requests"] = 0
		fields["unpriced"] = false
		fields["usageMonth"] = current
		delete(fields, "models")
	})
	return next, true
}

// AddUsage folds one call into a spend figure. price is the per-million rate
// of the model that answered; known=false marks the call unpriced.
func AddUsage(u UsageRecord, model string, call *Usage, price Pricing, priced bool) UsageRecord {
	if call == nil {
		return u
	}
	if u.Models == nil {
		u.Models = map[string]UsageRecord{}
	}
	u.Tokens.Input += call.Input
	u.Tokens.Output += call.Output
	u.Tokens.Cached += call.Cached
	u.Requests++
	u.LastUsed = time.Now()
	usd, ok := float64(0), false
	if priced {
		usd, ok = ComputeCost(call, price)
	}
	if ok {
		u.SpentUSD = round8(u.SpentUSD + usd)
	} else {
		u.Unpriced = true
	}
	if model != "" {
		bucket := u.Models[model]
		if bucket.Models == nil {
			bucket.Models = map[string]UsageRecord{}
		}
		bucket.Tokens.Input += call.Input
		bucket.Tokens.Output += call.Output
		bucket.Tokens.Cached += call.Cached
		bucket.Requests++
		if ok {
			bucket.SpentUSD = round8(bucket.SpentUSD + usd)
		}
		u.Models[model] = bucket
	}
	return u
}

// RemainingUSD is the face value left, or ok=false when the key carries no
// declared budget.
func RemainingUSD(rec *accounts.Record) (float64, bool) {
	face := FaceUSDOf(rec)
	if !(face > 0) {
		return 0, false
	}
	left := face - ReadUsage(rec).SpentUSD
	if left < 0 {
		left = 0
	}
	return left, true
}

func round8(v float64) float64 {
	return float64(int64(v*1e8+0.5)) / 1e8
}

// ModelsDiscovered returns the model ids discovered for this key.
func ModelsDiscovered(rec *accounts.Record) []string {
	fields := MistralFields(rec)
	raw, ok := fields["models"]
	list, isList := raw.([]any)
	if !ok || !isList {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

// WithModels returns a copy of rec carrying the discovered catalogue.
func WithModels(rec *accounts.Record, ids []string, at time.Time) *accounts.Record {
	list := make([]any, 0, len(ids))
	for _, id := range ids {
		list = append(list, id)
	}
	return WithMistralFields(rec, func(fields map[string]any) {
		fields["models"] = list
		fields["modelsDiscoveredAt"] = at.Unix()
	})
}

// ModelsDiscoveredAt is when the catalogue was last read (zero = never).
func ModelsDiscoveredAt(rec *accounts.Record) time.Time {
	fields := MistralFields(rec)
	if n, ok := intValue(fields["modelsDiscoveredAt"]); ok && n > 0 {
		return time.Unix(n, 0)
	}
	return time.Time{}
}

// RejectedReason is the stored \"this key is dead\" note (empty = healthy).
func RejectedReason(rec *accounts.Record) string {
	return MistralStringOf(MistralFields(rec), "rejectedReason", "lastError")
}

// AuthRestricted includes existing auth parks. Older versions also used the
// rejection field for spent budgets, which must still recover on refill.
func AuthRestricted(rec *accounts.Record) bool {
	reason := strings.TrimSpace(RejectedReason(rec))
	return reason != "" && !strings.HasPrefix(reason, "额度耗尽")
}

// WithRejection marks the key as parked, or clears the mark when reason is
// empty.
func WithRejection(rec *accounts.Record, reason string, at time.Time) *accounts.Record {
	return WithMistralFields(rec, func(fields map[string]any) {
		if reason == "" {
			delete(fields, "rejectedReason")
			delete(fields, "rejectedAt")
			delete(fields, "lastError")
			return
		}
		fields["rejectedReason"] = reason
		fields["rejectedAt"] = at.Unix()
	})
}

// Discover fetches the catalogue and persists it on the record via the caller's
// save function.
func Discover(ctx context.Context, client *Client, rec *accounts.Record, save func(*accounts.Record) error) ([]Model, error) {
	cred := CredentialOf(rec)
	if cred.Key == "" {
		return nil, ErrNoCredential
	}
	if client == nil {
		client = New(nil)
	}
	models, err := client.Models(ctx, cred.Key)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(models))
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	if save != nil {
		if err := save(WithModels(rec, ids, time.Now())); err != nil {
			return models, err
		}
	}
	return models, nil
}

// ProbeBalance refreshes the official budget & plan figures of one key.
// It queries GET /v1/billing/budget first (which returns real Vibe and API
// usage_percentage + initial_budget on official api.mistral.ai) and falls back
// to GET /v1/billing/subscription on deployments that do not route /budget.
func ProbeBalance(ctx context.Context, client *Client, rec *accounts.Record) (*Plan, error) {
	cred := CredentialOf(rec)
	if cred.Key == "" {
		return nil, ErrNoCredential
	}
	if client == nil {
		client = New(nil)
	}
	snap, err := client.Budget(ctx, cred.Key)
	if err == nil && snap != nil {
		scope := ScopeOfRecord(rec)
		active, _ := snap.ActiveDetail(scope)
		plan := &Plan{
			Name:        snap.PlanName,
			Status:      snap.PlanStatus,
			PaygEnabled: snap.PaygEnabledFor(scope),
			Budget:      snap,
		}
		if active != nil {
			plan.CreditUSD = active.RemainingUSD
			plan.HasCredit = true
		}
		return plan, nil
	}
	if errors.Is(err, ErrKeyRejected) || errors.Is(err, ErrBillingForbidden) {
		return nil, err
	}
	// Fallback to /v1/billing/subscription for non-official proxies or older mocks.
	subPlan, subErr := client.Subscription(ctx, cred.Key)
	if errors.Is(subErr, ErrKeyRejected) {
		return nil, subErr
	}
	if subErr == nil {
		return subPlan, nil
	}
	return nil, err
}

// ChatBody renders the outbound body of one attempt from a decoded
// map[string]any (the importer and the panel speak plain maps).
func ChatBody(payload map[string]any, model string, historyLimit int) ([]byte, int, error) {
	if payload == nil {
		return nil, 0, ErrEmptyBody
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, err
	}
	obj, err := jsonx.UnmarshalObj(raw)
	if err != nil {
		return nil, 0, err
	}
	return PrepareBody(obj, model, historyLimit)
}

// PlanView is the panel-facing shape of a balance probe.
func PlanView(p *Plan) map[string]any {
	if p == nil {
		return map[string]any{}
	}
	out := map[string]any{"plan": p.Name, "status": p.Status}
	if p.HasCredit {
		out["creditUsd"] = p.CreditUSD
	}
	return out
}

// MarshalShare is a convenience for tests and the panel: the record's spend
// figures as they are persisted.
func MarshalShare(u UsageRecord) []byte {
	raw, err := json.Marshal(map[string]any{
		"usedUsd": round8(u.SpentUSD), "requests": u.Requests, "unpriced": u.Unpriced,
		"tokens": u.Tokens, "models": len(u.Models),
	})
	if err != nil {
		return []byte("{}")
	}
	return raw
}

var _ = fmt.Sprintf
