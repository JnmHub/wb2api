package openai

import (
	"net/http"
	"slices"
	"time"

	"wb2api/internal/gateway/anthropic"
	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream/mistral"
)

// Only the bridge's structured usage_limit refusal, before any response was
// committed, can rotate an ACP turn on quota grounds. Ordinary 429s are not it.
func (h *Handler) vibeRefused(q *request, a *pool.Account, resp *http.Response) bool {
	if a.Realm != realm.MistralVibe || resp.StatusCode != 429 || resp.Header.Get("X-Vibe-Quota") != "exhausted" {
		return false
	}
	h.persistRecord(a.MarkCreditsExhausted(time.Now()))
	q.demote(h, a)
	q.at.last429, q.at.last429Detail = true, "Vibe allowance exhausted"
	q.lastRetryAfter = resp.Header.Get("Retry-After")
	return true
}

// An empty pool, a busy account, a cooldown and an unknown balance are not
// proof of exhaustion. Ignore accounts outside the caller's allowed set.
func (h *Handler) allVibeSpent(q *request) bool {
	found := false
	for _, a := range h.Pool.RealmAccounts(realm.MistralVibe) {
		if !a.Enabled() || a.Record().AccessToken == "" || !accountAllowed(q.keyAccounts, a.UID) {
			continue
		}
		if !a.VibeExhausted() {
			return false
		}
		found = true
	}
	return found
}

func studioCompatible(rec *accounts.Record, model string) bool {
	if pool.MistralScope(rec) != mistral.ScopeStudio || !mistral.RecordAllowsModel(rec, model) {
		return false
	}
	ids := mistral.ModelsDiscovered(rec)
	return len(ids) == 0 || slices.ContainsFunc(ids, func(id string) bool { return mistral.WireName(id) == model })
}

// Also checked after capacity waits, when a record may have changed scope.
func (h *Handler) routeAllows(q *request, a *pool.Account) bool {
	if !accountAllowed(q.keyAccounts, a.UID) {
		return false
	}
	if a.Realm != realm.Mistral {
		return !q.vibeFallback
	}
	rec := a.Record()
	if rec.Source == mistral.VibeLinkSource {
		uid, _ := mistral.MistralFields(rec)["vibeUID"].(string)
		parent := h.Pool.Get(uid)
		if parent == nil || parent.Realm != realm.MistralVibe || !parent.Enabled() || parent.Record().AccessToken != rec.AccessToken {
			return false
		}
	}
	return !q.vibeFallback || studioCompatible(rec, q.model)
}

func (h *Handler) useStudio(q *request, key *settings.APIKey) bool {
	if !h.Settings.VibeStudioFallback() || h.guard().HoldRemaining(realm.Mistral) > 0 ||
		mistral.ScopeName(mistralScopeRequest(q.r, q.payload)) == mistral.ScopeVibe ||
		(key != nil && mistral.ScopeName(key.MistralScope) == mistral.ScopeVibe) {
		return false
	}
	// Prefer the exact catalogue ID; the Vibe CLI and Studio also use these
	// two different spellings for the same models.
	models := []string{mistral.WireName(q.model)}
	switch models[0] {
	case "mistral-medium-3.5":
		models = append(models, "mistral-medium-latest")
	case "mistral-large-4-0":
		models = append(models, "mistral-large-4")
	}
	target := ""
	for _, model := range models {
		if h.Settings.ModelBanned(model) || (key != nil && !key.AllowsModel(model)) {
			continue
		}
		for _, a := range h.Pool.RealmAccounts(realm.Mistral) {
			if h.routeAllows(q, a) && studioCompatible(a.Record(), model) && a.HealthReady(model, time.Now()) {
				target = model
				break
			}
		}
		if target != "" {
			break
		}
	}
	if target == "" {
		return false
	}
	if len(q.vibeMessages) > 0 {
		if !(&Messages{Chat: h}).enabled() {
			return false
		}
		opt := anthropic.Options{}
		if h.Catalog != nil {
			opt.MaxOutputTokens = h.Catalog.MaxOutputTokens
		}
		chat, err := anthropic.ToChat(q.payload.Clone(), opt)
		if err != nil {
			return false
		}
		q.payload, q.sink, q.vibeMessages = chat, h.messagesSink(q.stream), nil
	}
	if q.clientModel == "" && target != q.model {
		q.clientModel = q.model
	}
	q.realm, q.model, q.mistralScope, q.vibeFallback = realm.Mistral, target, mistral.ScopeStudio, true
	q.payload.Set("model", target)
	q.shaped, q.effortDone = q.payload, false
	q.at = attemptState{tried: map[string]struct{}{}, charged: map[string]bool{}}
	q.lastRetryAfter, q.upstreamCode = "", ""
	q.keyDenied = h.accountsDeniedFor(q.keyAccounts)
	return true
}

func mistralRoute(q *request, rec *accounts.Record) *MistralRoute {
	switch rec.Realm {
	case realm.MistralVibe:
		scope := mistral.ScopeVibe
		if rec.Credits["platform"] == "Studio API" {
			scope = mistral.ScopeStudio
		}
		return &MistralRoute{Realm: rec.Realm, Scope: scope}
	case realm.Mistral:
		scope := mistral.ScopeName(q.mistralScope)
		if scope == "" {
			scope = pool.MistralScope(rec)
		}
		return &MistralRoute{Realm: rec.Realm, Scope: scope, Fallback: q.vibeFallback}
	}
	return nil
}
