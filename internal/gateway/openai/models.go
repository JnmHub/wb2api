package openai

import (
	"encoding/json"
	"math"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"wb2api/internal/catalog"
	"wb2api/internal/jsonx"
	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream/codearts"
	"wb2api/internal/upstream/mistralvibe"
)

// Info serves the read-only gateway endpoints: /v1/models (and /models),
// /v1/balance-summary and /health.
type Info struct {
	// Chat supplies API-key authentication and the default realm.
	Chat    *Handler
	Pool    *pool.Pool
	Catalog *catalog.Service
	// HealthExtra adds optional backend status (Postgres/Redis) to /health.
	HealthExtra func() map[string]any
}

// Register adds the routes to mux.
func (i *Info) Register(mux *http.ServeMux) {
	mux.HandleFunc("/v1/models", i.models)
	mux.HandleFunc("/models", i.models)
	mux.HandleFunc("/v1/balance-summary", i.balance)
	mux.HandleFunc("/health", i.health)
}

func (i *Info) defaultRealm() string { return i.Chat.activeRealm() }

// requestRealm mirrors the chat path: the realm bound to the API key, then
// X-Realm, then ?realm=, then the pinned account's realm, then the active one.
// "all" is accepted for listings. Unknown values fall back so a client cannot
// grow the per-realm cache.
func (i *Info) requestRealm(r *http.Request, key *settings.APIKey) string {
	bound := ""
	if key != nil {
		bound = key.Realm
	}
	for _, c := range []string{bound, r.Header.Get("X-Realm"), r.URL.Query().Get("realm")} {
		norm := strings.ToLower(strings.TrimSpace(c))
		if norm == "all" || (norm != "" && realm.Valid(norm)) {
			return norm
		}
	}
	if p := PinnedFrom(r.Context()); p != nil {
		return p.Realm
	}
	return i.defaultRealm()
}

func readOnly(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return false
	}
	return true
}

func writeObj(w http.ResponseWriter, r *http.Request, status int, v any) {
	b, err := jsonx.Marshal(v)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "cannot encode response", "server_error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(append(b, '\n'))
	}
}

// pyFloat spells a float like Python's repr (100.0, not 100).
func pyFloat(f float64) json.Number {
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsAny(s, ".eE") {
		s += ".0"
	}
	return json.Number(s)
}

func (i *Info) authorize(w http.ResponseWriter, r *http.Request) (*settings.APIKey, bool) {
	k, ok := i.Chat.Authenticate(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "missing or invalid API key", "invalid_request_error")
		return nil, false
	}
	return k, true
}

func (i *Info) models(w http.ResponseWriter, r *http.Request) {
	if !readOnly(w, r) {
		return
	}
	boundKey, ok := i.authorize(w, r)
	if !ok {
		return
	}
	if boundKey != nil && boundKey.BoundRealmMissing != "" {
		writeError(w, http.StatusForbidden, "API Key 绑定的渠道已不存在或已被删除", "permission_error")
		return
	}
	if boundKey != nil && strings.TrimSpace(boundKey.Realm) != "" {
		bound := strings.ToLower(strings.TrimSpace(boundKey.Realm))
		if !realm.Valid(bound) {
			writeError(w, http.StatusForbidden, "API Key 绑定的渠道已不存在或已被删除", "permission_error")
			return
		}
		if p := PinnedFrom(r.Context()); p != nil && p.Realm != bound {
			writeError(w, http.StatusForbidden, "API Key 绑定的渠道与指定账号不匹配", "permission_error")
			return
		}
	}
	rl := i.requestRealm(r, boundKey)
	var data []*jsonx.Obj
	var meta catalog.Meta
	if realm.IsCodeArts(rl) {
		// The WorkBuddy catalogue describes another vendor's models; a
		// CodeArts channel advertises what its accounts declare they can serve.
		data, meta = i.codeartsModels(rl), catalog.Meta{Source: "codearts"}
	} else if realm.IsRaccoon(rl) {
		// Same rule for raccoon: the channel's own discovered catalogue (or
		// its shipped snapshot), never the WorkBuddy model list.
		data, meta = i.raccoonModels(rl)
	} else if realm.IsMistral(rl) {
		// mistral.ai models are its own catalogue: the shipped presets plus
		// every id discovered for a pool key.
		data, meta = i.mistralModels()
	} else if rl == realm.MistralVibe {
		acc := PinnedFrom(r.Context())
		if acc != nil && (acc.Realm != rl || !acc.Enabled() || (boundKey != nil && !boundKey.AllowsAccount(acc.UID))) {
			writeError(w, http.StatusForbidden, "account unavailable for Mistral Vibe", "permission_error")
			return
		}
		if acc == nil && i.Chat != nil && i.Chat.Pool != nil {
			for _, a := range i.Chat.Pool.All() {
				if a.Realm == rl && a.Enabled() && (boundKey == nil || boundKey.AllowsAccount(a.UID)) {
					acc = a
					break
				}
			}
		}
		key := ""
		if acc != nil {
			key = acc.Record().AccessToken
		}
		models, err := mistralvibe.Models(r.Context(), key, false)
		if err != nil {
			writeError(w, 502, err.Error(), "server_error")
			return
		}
		for _, m := range models {
			e := jsonx.NewObj()
			e.Set("id", m.ID)
			e.Set("name", m.Name)
			e.Set("object", "model")
			e.Set("owned_by", rl)
			e.Set("context_length", m.Limit.Context)
			e.Set("max_output_tokens", m.Limit.Output)
			e.Set("capabilities", m.Capabilities)
			if m.Reasoning {
				e.Set("reasoning", true)
				e.Set("variants", m.Variants)
			}
			data = append(data, e)
		}
		meta = catalog.Meta{Source: rl}
	} else if realm.IsGoogleAIPlan(rl) {
		data, meta = i.googleAIModels()
	} else if realm.IsCustom(rl) {
		data, meta = i.customModels(rl)
	} else {
		data, meta = i.Catalog.Entries(r.Context(), rl)
	}
	list := make([]any, 0, len(data))
	pinned := PinnedFrom(r.Context())
	filterByKey := i.Chat != nil && i.Chat.Settings != nil && i.Chat.Settings.FilterModelsByKey()
	onlyAvailable := i.Chat != nil && i.Chat.Settings != nil && i.Chat.Settings.ModelsOnlyAvailable()
	now := time.Now()
	for _, d := range data {
		id, _ := d.Get("id").(string)
		// a local deny-list keeps blocked models out of every client's picker
		if i.Chat != nil && i.Chat.Settings != nil && i.Chat.Settings.ModelBanned(id) {
			continue
		}
		if filterByKey && boundKey != nil && len(boundKey.Models) > 0 && !boundKey.AllowsModel(id) {
			continue
		}
		// a pinned route lists what that account can actually take
		if pinned != nil && pinned.ModelDisabled(id) {
			continue
		}
		if onlyAvailable && !i.modelReachable(rl, id, boundKey, now) {
			continue
		}
		list = append(list, d)
	}
	// Aliases are advertised next to the real ids so a client configured with a
	// claude-* style name can discover that this gateway serves it.
	if i.Chat != nil && i.Chat.Settings != nil {
		for alias, target := range i.Chat.Settings.ModelAliases() {
			if pinned != nil || (filterByKey && boundKey != nil && !boundKey.AllowsModel(alias)) {
				continue
			}
			var src *jsonx.Obj
			for _, d := range data {
				if id, _ := d.Get("id").(string); strings.EqualFold(id, target) {
					src = d
					break
				}
			}
			if src == nil {
				continue
			}
			raw, err := jsonx.MarshalPy(src)
			if err != nil {
				continue
			}
			clone, err := jsonx.UnmarshalObj(raw)
			if err != nil {
				continue
			}
			clone.Set("id", alias)
			clone.Set("alias_of", target)
			list = append(list, clone)
		}
	}
	out := jsonx.NewObj()
	out.Set("object", "list")
	out.Set("data", list)
	out.Set("realm", rl)
	m := jsonx.NewObj()
	m.Set("source", meta.Source)
	m.Set("fetched_at", pyFloat(meta.FetchedAt))
	if meta.FileMtime != nil {
		m.Set("file_mtime", pyFloat(*meta.FileMtime))
	} else {
		m.Set("file_mtime", nil)
	}
	out.Set("catalog", m)
	writeObj(w, r, http.StatusOK, out)
}

// codeartsModels builds /v1/models for a CodeArts channel from what the pool's
// accounts declare (account file: extra.codearts.models). Nothing is invented:
// advertising a model the upstream never registered only earns
// InferHub.002002009 on the first real call.
func (i *Info) codeartsModels(rl string) []*jsonx.Obj {
	seen := map[string]bool{}
	benefit := map[string]bool{}
	var ids []string
	if i.Chat != nil && i.Chat.Pool != nil {
		for _, a := range i.Chat.Pool.All() {
			if a == nil || a.Realm != rl {
				continue
			}
			rec := a.Record()
			for _, id := range codearts.ModelsOf(rec) {
				if !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
				if codearts.IsBenefitModel(rec, id) {
					benefit[id] = true
				}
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
		e.Set("owned_by", "codearts")
		if benefit[id] {
			e.Set("benefit", true)
		}
		out = append(out, e)
	}
	return out
}

// modelReachable reports whether some account of this realm — honouring both
// the key's account allow-list and per-account model state — could serve model
// right now. Used only when the panel asks /v1/models to hide dead models.
func (i *Info) modelReachable(realm, model string, key *settings.APIKey, now time.Time) bool {
	if i.Chat == nil || i.Chat.Pool == nil {
		return true
	}
	var patterns []string
	if key != nil {
		patterns = key.Accounts
	}
	for _, a := range i.Chat.Pool.All() {
		if a == nil || a.Realm != realm || a.ModelDisabled(model) {
			continue
		}
		if !accountAllowed(patterns, a.UID) {
			continue
		}
		if a.Ready(model, now) {
			return true
		}
	}
	return false
}

func toFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	case float64:
		return t, true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case bool:
		if t {
			return 1, true
		}
		return 0, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f, err == nil
	}
	return 0, false
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// balance sums the cached credit snapshots without any account-identifying
// field. It never refreshes credits upstream: a balance widget may poll this
// often. Unknown snapshots stay unknown instead of reading as zero.
func (i *Info) balance(w http.ResponseWriter, r *http.Request) {
	if !readOnly(w, r) {
		return
	}
	boundKey, ok := i.authorize(w, r)
	if !ok {
		return
	}
	if boundKey != nil && boundKey.BoundRealmMissing != "" {
		writeError(w, http.StatusForbidden, "API Key 绑定的渠道已不存在或已被删除", "permission_error")
		return
	}
	if boundKey != nil && strings.TrimSpace(boundKey.Realm) != "" {
		bound := strings.ToLower(strings.TrimSpace(boundKey.Realm))
		if !realm.Valid(bound) {
			writeError(w, http.StatusForbidden, "API Key 绑定的渠道已不存在或已被删除", "permission_error")
			return
		}
		if p := PinnedFrom(r.Context()); p != nil && p.Realm != bound {
			writeError(w, http.StatusForbidden, "API Key 绑定的渠道与指定账号不匹配", "permission_error")
			return
		}
	}
	rl := i.requestRealm(r, boundKey)
	enabled, known := 0, 0
	total := 0.0
	var updated float64
	haveStamp := false
	for _, a := range i.Pool.All() {
		rec := a.Record()
		if !a.Enabled() || (rl != "all" && rec.Realm != rl) {
			continue
		}
		enabled++
		remain, ok := toFloat(rec.Credits["remain"])
		if !ok || !finite(remain) || remain < 0 {
			continue
		}
		total += remain
		known++
		if st, ok := toFloat(rec.Credits["updated_at"]); ok && finite(st) {
			if !haveStamp || st > updated {
				updated, haveStamp = st, true
			}
		}
	}
	out := jsonx.NewObj()
	if known > 0 {
		rounded, _ := strconv.ParseFloat(strconv.FormatFloat(total, 'f', 2, 64), 64)
		out.Set("balance", pyFloat(rounded))
	} else {
		out.Set("balance", nil)
	}
	out.Set("unit", "credit")
	out.Set("realm", rl)
	out.Set("accounts_enabled", json.Number(strconv.Itoa(enabled)))
	out.Set("accounts_with_credit_data", json.Number(strconv.Itoa(known)))
	if haveStamp {
		out.Set("updated_at", pyFloat(updated))
	} else {
		out.Set("updated_at", nil)
	}
	writeObj(w, r, http.StatusOK, out)
}

// health always answers (launchers use it to detect a running copy) but only
// shows account identity to an authorised caller.
func (i *Info) health(w http.ResponseWriter, r *http.Request) {
	if !readOnly(w, r) {
		return
	}
	_, authed := i.Chat.Authenticate(r)
	ready := 0
	for _, rl := range []string{realm.Intl, realm.CN} {
		ready += i.Pool.ReadyCount(rl, "")
	}
	out := jsonx.NewObj()
	out.Set("ok", true)
	out.Set("status", "ok")
	out.Set("realm", i.defaultRealm())
	out.Set("accounts", json.Number(strconv.Itoa(i.Pool.Len())))
	out.Set("accounts_ready", json.Number(strconv.Itoa(ready)))
	out.Set("api_key_required", i.Chat.KeyRequired())
	if i.HealthExtra != nil {
		for k, v := range i.HealthExtra() {
			out.Set(k, v)
		}
	}
	if authed {
		var rep *pool.Account
		for _, a := range i.Pool.All() {
			if a.Record().AccessToken != "" {
				rep = a
				break
			}
			if rep == nil {
				rep = a
			}
		}
		if rep == nil {
			for _, k := range []string{"uid", "domain", "issuer", "credential_file", "expires_at"} {
				out.Set(k, nil)
			}
		} else {
			rec := rep.Record()
			out.Set("uid", rec.UID)
			out.Set("domain", rec.Domain)
			out.Set("issuer", realm.JWTIssuer(rec.AccessToken))
			if rec.Path != "" {
				out.Set("credential_file", filepath.Base(rec.Path))
			} else {
				out.Set("credential_file", nil)
			}
			out.Set("expires_at", json.Number(strconv.FormatInt(rec.ExpiresAt, 10)))
		}
	}
	writeObj(w, r, http.StatusOK, out)
}
