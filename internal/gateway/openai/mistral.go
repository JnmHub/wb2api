package openai

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"wb2api/internal/catalog"
	"wb2api/internal/jsonx"
	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
)

// This file holds the mistral channel's gateway-side orchestration. The upstream
// knowledge (URLs, headers, body shape, error codes) lives in
// internal/upstream/mistral; nothing here may reach into the WorkBuddy shaping
// layer.

// classifyMistral files one mistral failure. handled=false means "not a
// mistral-specific verdict" and lets the generic status switch take over.
func (h *Handler) classifyMistral(q *request, acc *pool.Account, status int, body []byte,
	observed *accounts.Record, now time.Time) (result, bool) {
	if !realm.IsMistral(acc.Realm) {
		return result{}, false
	}
	verdict := mistral.Classify(status, redactBody(body, observed), now)
	if verdict.Code != 0 {
		q.upstreamCode = itoaCode(verdict.Code)
	}
	switch verdict.Class {
	case mistral.ClassOK:
		return result{}, false

	case mistral.ClassKeyDead:
		// An opaque API key has no refresh: the only repair is a new key, so
		// park the account and let the next one serve.
		h.markMistralKeyDead(acc, observed, "HTTP "+itoa(status)+": "+truncate(verdict.Message, 200), now)
		q.demote(h, acc)
		h.logger().Warn("mistral key rejected by the upstream; parked",
			"account", short(acc.UID), "status", status)
		return result{kind: retry, status: status, body: body}, true

	case mistral.ClassQuota:
		// 402 is a monthly allowance exhaustion signal, NOT a dead key (401/403).
		// Never write rejectedReason here: one key owns both Vibe ($300) and
		// Studio ($30), so we first try failing over this same key to its other
		// wallet (retrySame), then fall through to other keys/scopes, and only
		// cool this key until next month's UTC reset when both wallets are spent.
		rec := observedOrCurrent(acc, observed)
		scope := pool.MistralScope(rec)
		spent := detectExhaustedMistralScope(verdict, body, scope)
		studioOnly := q.vibeFallback || (rec.Source == mistral.VibeLinkSource && scope == mistral.ScopeStudio)
		if studioOnly {
			spent = mistral.ScopeStudio
		}
		if q.mistralKeySpent == nil {
			q.mistralKeySpent = map[string]map[string]bool{}
		}
		if q.mistralKeySpent[acc.UID] == nil {
			q.mistralKeySpent[acc.UID] = map[string]bool{}
		}
		q.mistralKeySpent[acc.UID][spent] = true

		_ = pool.SaveMistralUpdate(h.Pool, acc, observed, h.Persist, func(r *accounts.Record) *accounts.Record {
			return mistral.MarkWalletExhausted(r, spent, now)
		})

		if studioOnly {
			q.demote(h, acc)
			return result{kind: retry, status: status, body: body}, true
		}
		if nextScope, ok := h.trySwitchSameKeyBudget(q, acc, observed, spent, now); ok {
			h.logger().Warn("mistral key wallet exhausted; switching same key to other wallet",
				"account", short(acc.UID), "spent", spent, "next", nextScope)
			return result{kind: retrySame, status: status, body: body}, true
		}

		if h.switchMistralScope(q, acc, spent, now) {
			q.demote(h, acc)
			h.logger().Warn("mistral budget spent; falling through to the other budget",
				"account", short(acc.UID), "spent", spent, "next", pool.MistralOtherScope(spent))
			return result{kind: retry, status: status, body: body}, true
		}

		until := acc.NoteBalanceCooledUntil("mistral 额度全部耗尽: "+truncate(verdict.Message, 120),
			pool.MistralNextRefresh(now), now)
		q.demote(h, acc)
		h.logger().Warn("mistral channel out of budget on every key; cooled until the monthly refresh",
			"account", short(acc.UID), "until", until.Format(time.RFC3339))
		return result{kind: retry, status: status, body: body}, true

	case mistral.ClassRateLimited:
		q.at.last429, q.at.last429Detail = true, truncate(verdict.Message, 600)
		wait := 60 * time.Second
		var until time.Time
		if !verdict.Reset.IsZero() {
			until = verdict.Reset
			if d := time.Until(verdict.Reset); d > time.Second {
				wait = d
			}
		}
		if rec, isNew := acc.NoteModelError(q.model, until, wait, "mistral rate limited",
			truncate(verdict.Message, 200), now); isNew && rec != nil {
			h.persistRecord(rec)
		}
		q.demote(h, acc)
		h.logger().Warn("mistral model throttled", "account", short(acc.UID),
			"model", q.model, "retry_in", wait.Round(time.Second))
		return result{kind: retry, status: status, body: body}, true

	case mistral.ClassRejected:
		// The body itself is what the upstream refused (image ceiling, schema
		// violation). The key and the model are healthy, so a retry or a
		// failover would send the identical body to another account and earn
		// the identical 400/422 -- and, for a shared key pool, an extra charge.
		// Log the redacted upstream validation detail for operator visibility,
		// and report it once.
		h.logger().Warn("mistral request rejected by upstream",
			"account", short(acc.UID), "model", q.model, "status", status,
			"code", verdict.Code, "detail", truncate(verdict.Message, 400))
		return result{kind: stop, status: status, body: body}, true

	case mistral.ClassBlocked:
		// This channel does not rewrite prompts: a moderation verdict is final
		// for this turn's content, and retrying the same prompt is pointless.
		return result{kind: stop, status: status, body: body}, true
	}
	return result{}, false
}

// markMistralKeyDead persists the terminal state of a refused key. The
// fingerprint check keeps a concurrent re-import (a fresh key on the same
// record) from inheriting the old key's rejection.
func (h *Handler) markMistralKeyDead(acc *pool.Account, observed *accounts.Record, reason string, now time.Time) {
	if acc == nil {
		return
	}
	current := acc.Record()
	if !realm.IsMistral(current.Realm) || mistral.AuthRestricted(current) {
		return
	}
	if observed != nil && mistral.CredentialOf(current).Fingerprint != mistral.CredentialOf(observed).Fingerprint {
		return
	}
	err := pool.SaveMistralUpdate(h.Pool, acc, observed, h.Persist, func(rec *accounts.Record) *accounts.Record {
		return mistral.WithRejection(rec, firstNonEmptyStr(reason, "被上游拒绝"), now)
	})
	if err != nil {
		h.logger().Warn("mistral rejection state not persisted", "account", short(acc.UID), "err", err)
	}
}

// noteMistralUsage folds one call's token figures into the key's local spend
// figure. Mistral reports a running total in the last SSE frame rather than per
// chunk, so the caller hands over the settled record once.
func (h *Handler) noteMistralUsage(acc *pool.Account, model string, usage *mistral.Usage) {
	if acc == nil || usage == nil || !realm.IsMistral(acc.Realm) {
		return
	}
	rec := acc.Record()
	if !realm.IsMistral(rec.Realm) {
		return
	}
	price, priced := mistral.PriceFor(model)
	if h.Pricing != nil {
		if p, src, ok := h.Pricing.Price(model); ok && src == "policy" {
			price = mistral.Pricing{In: p.Input, Out: p.Output, Cached: p.CacheRead}
			priced = true
		}
	}
	current := mistral.ReadUsage(rec)
	next := mistral.AddUsage(current, model, usage, price, priced)
	if err := pool.SaveMistralUpdate(h.Pool, acc, rec, h.Persist, func(r *accounts.Record) *accounts.Record {
		return mistral.WithUsage(r, next)
	}); err != nil {
		h.logger().Warn("mistral usage not persisted", "account", short(acc.UID), "err", err)
	}
}

// mistralScopeFor resolves the scope a request may draw from: the request's
// explicit header wins (X-Mistral-Scope or ?scope=, already parsed into
// q.mistralScope), then the API key's binding.
func (h *Handler) mistralScopeFor(q *request) string {
	if q == nil {
		return ""
	}
	if s := mistral.ScopeName(q.mistralScope); s != "" {
		return s
	}
	if h == nil || h.Pool == nil {
		return ""
	}
	return mistral.ScopeName(q.keyMistralScope)
}

// switchMistralScope applies the "spent budget falls through to the other one"
// rule. It returns true when the next pick should run against the other budget,
// and false when every budget is spent (the caller then cools the channel).
//
// The switch is idempotent per request: q.mistralScope is pinned to the new
// budget so a later pick re-picks inside it, and the spent one is remembered so
// a second 402 does not bounce between the two.
func (h *Handler) switchMistralScope(q *request, acc *pool.Account, spent string, now time.Time) bool {
	if h.Pool == nil || q == nil || !h.Pool.MistralAutoSwitchEnabled() {
		return false
	}
	spent = mistral.ScopeName(spent)
	if spent == "" {
		spent = pool.MistralScope(acc.Record())
	}
	other := pool.MistralOtherScope(spent)
	if other == "" || q.mistralSpent[other] {
		return false
	}
	if q.mistralSpent == nil {
		q.mistralSpent = map[string]bool{}
	}
	q.mistralSpent[spent] = true
	if h.Pool.MistralScopeExhausted(other) {
		q.mistralSpent[other] = true
		return false
	}
	// Pin the whole rest of this request to the surviving budget, and exclude
	// every account that spends from the dead one so the retry cannot land back
	// on it.
	q.mistralScope = other
	for uid := range h.Pool.FocusMistralScope(other) {
		if q.keyDenied == nil {
			q.keyDenied = map[string]struct{}{}
		}
		q.keyDenied[uid] = struct{}{}
	}
	return true
}

// observedOrCurrent prefers the record the attempt was made with (it carries
// the scope that was actually used) and falls back to the live one.
func observedOrCurrent(acc *pool.Account, observed *accounts.Record) *accounts.Record {
	if observed != nil {
		return observed
	}
	if acc != nil {
		return acc.Record()
	}
	return nil
}

// detectExhaustedMistralScope identifies which of Mistral's two wallets (vibe
// or studio/api) returned HTTP 402, falling back to the attempt's active scope.
func detectExhaustedMistralScope(verdict mistral.Verdict, body []byte, fallback string) string {
	haystack := strings.ToLower(verdict.Message + " " + string(body))
	switch {
	case strings.Contains(haystack, "billing_vibe_budget_exhausted"),
		strings.Contains(haystack, "vibe_budget"),
		strings.Contains(haystack, "vibe budget"):
		return mistral.ScopeVibe
	case strings.Contains(haystack, "billing_api_budget_exhausted"),
		strings.Contains(haystack, "api_budget"),
		strings.Contains(haystack, "api budget"):
		return mistral.ScopeStudio
	}
	if s := mistral.ScopeName(fallback); s != "" {
		return s
	}
	return mistral.ScopeVibe
}

// trySwitchSameKeyBudget fails one Mistral key over from its exhausted wallet
// (vibe <-> studio) to its surviving wallet on the same key when auto-switch is
// enabled and the caller did not pin the exhausted scope.
func (h *Handler) trySwitchSameKeyBudget(q *request, acc *pool.Account, observed *accounts.Record, spent string, now time.Time) (string, bool) {
	if acc == nil || q == nil {
		return "", false
	}
	if h.Pool != nil && !h.Pool.MistralAutoSwitchEnabled() {
		return "", false
	}
	other := pool.MistralOtherScope(spent)
	if other == "" {
		return "", false
	}
	if q.mistralKeySpent[acc.UID][other] {
		return "", false
	}
	// Honor an explicit caller/API-key scope pin that forbids the other wallet.
	if pinned := h.mistralScopeFor(q); pinned != "" && pinned != other {
		return "", false
	}
	cur := acc.Record()
	vibe, api := mistral.DualWalletState(cur)
	otherWallet := api
	if other == mistral.ScopeVibe {
		otherWallet = vibe
	}
	if !otherWallet.Payg && otherWallet.LeftUSD <= 0 {
		return "", false
	}
	if err := pool.SaveMistralUpdate(h.Pool, acc, observed, h.Persist, func(r *accounts.Record) *accounts.Record {
		return mistral.SwitchScope(r, other)
	}); err != nil {
		h.logger().Warn("mistral same-key scope switch not persisted", "account", short(acc.UID), "next", other, "err", err)
		return "", false
	}
	acc.ReviveBalanceCooldown()
	return other, true
}

// mistralModels builds /v1/models for the channel from what the pool's keys
// declare: the shipped catalogue plus every id discovered for a key. A model
// only one key can call stays listed: the picker filters per account.
func (i *Info) mistralModels() ([]*jsonx.Obj, catalog.Meta) {
	seen := map[string]bool{}
	var ids []string
	add := func(id string) {
		id = mistral.Canonical(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}
	for _, p := range mistral.DefaultModels() {
		add(p.ID)
	}
	var fetchedAt int64
	if i.Chat != nil && i.Chat.Pool != nil {
		for _, a := range i.Chat.Pool.All() {
			if a == nil || !realm.IsMistral(a.Realm) {
				continue
			}
			rec := a.Record()
			for _, id := range mistral.ModelsDiscovered(rec) {
				add(id)
			}
			if at := mistral.ModelsDiscoveredAt(rec); at.Unix() > fetchedAt {
				fetchedAt = at.Unix()
			}
		}
	}
	sort.Strings(ids)
	out := make([]*jsonx.Obj, 0, len(ids))
	for _, id := range ids {
		e := jsonx.NewObj()
		e.Set("id", id)
		e.Set("object", "model")
		e.Set("created", 0)
		e.Set("owned_by", "mistral")
		out = append(out, e)
	}
	meta := catalog.Meta{Source: "mistral"}
	if fetchedAt > 0 {
		meta.FetchedAt = float64(fetchedAt)
	}
	return out, meta
}

// mistralRejectsModel reports whether every visible mistral key refuses the
// model. An unknown id is refused up front: Mistral answers it with a 400 that
// would otherwise burn an attempt.
func (h *Handler) mistralRejectsModel(q *request, pinned *pool.Account) bool {
	if q.model == "" {
		return true
	}
	if pinned != nil {
		if pinned.Realm != realm.Mistral {
			return false
		}
		return !mistral.RecordAllowsModel(pinned.Record(), q.model)
	}
	if h.Pool == nil {
		return mistral.Preset(q.model) == nil
	}
	visible := false
	for _, a := range h.Pool.RealmAccounts(realm.Mistral) {
		if a == nil {
			continue
		}
		if !accountAllowed(q.keyAccounts, a.UID) {
			continue
		}
		visible = true
		if mistral.RecordAllowsModel(a.Record(), q.model) {
			return false
		}
	}
	return visible || mistral.Preset(q.model) == nil
}

// mistralBlockedModel reports a settings-level ban, mirroring the raccoon rule.
func (h *Handler) mistralBlockedModel(q *request) bool {
	if h == nil || h.Settings == nil || q == nil || q.model == "" {
		return false
	}
	return h.Settings.ModelBanned(mistral.WireName(q.model))
}

// mistralScopeRequest reads the request's explicit budget scope: the
// X-Mistral-Scope header wins, then ?scope=, then a body field.
func mistralScopeRequest(r *http.Request, payload *jsonx.Obj) string {
	if r != nil {
		if v := strings.TrimSpace(r.Header.Get("X-Mistral-Scope")); v != "" {
			return v
		}
		if v := strings.TrimSpace(r.URL.Query().Get("scope")); v != "" {
			return v
		}
	}
	if payload != nil {
		if v, ok := payload.Str("mistral_scope"); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
