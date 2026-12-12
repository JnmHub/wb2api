package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"wb2api/internal/catalog"
	"wb2api/internal/guards"
	"wb2api/internal/jsonx"
	"wb2api/internal/pool"
	"wb2api/internal/pricing"
	"wb2api/internal/realm"
	"wb2api/internal/realmswitch"
	"wb2api/internal/sched"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream"
	"wb2api/internal/upstream/codearts"
	"wb2api/internal/upstream/googleai"
	"wb2api/internal/upstream/mistral"
	"wb2api/internal/upstream/mistralvibe"
	"wb2api/internal/upstream/raccoon"
)

// Settings serves the settings page: realm switch, API keys, limits, switches,
// timeouts, prompt mode, proxy slots and the model catalogue.
type Settings struct {
	Store           *settings.Store
	Pool            *pool.Pool
	Up              *upstream.Manager
	Realm           *realmswitch.Switch
	Guards          *guards.Scanner
	Catalog         *catalog.Service
	Ops             *OpsGate
	Pricing         *pricing.Store
	Sched           *sched.Stats
	HasRedis        bool
	DefaultInflight int
}

func (s *Settings) globalInflightFallback() int {
	if s.Store != nil {
		ov := s.Store.RuntimeOverrides()
		if ov.PerAccountInflight != nil || ov.RedisInflight != nil {
			return s.Store.RuntimeConfig().GlobalInflight()
		}
		if g := s.Store.RuntimeConfig().GlobalInflight(); g > 0 {
			return g
		}
	}
	return s.DefaultInflight
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeN(w, r, v, 1<<20)
}

// decodeN is decode with an explicit body ceiling: imports can legitimately be
// a few megabytes (thousands of accounts), while every other write stays small.
func decodeN(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, limit))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func mask(secret string) string {
	if secret == "" {
		return ""
	}
	if len(secret) <= 10 {
		return strings.Repeat("•", len(secret))
	}
	return secret[:4] + "…" + secret[len(secret)-4:]
}

func keyView(k settings.APIKey) map[string]any {
	return map[string]any{
		"id": k.ID, "name": k.Name, "key_preview": mask(k.Key), "realm": k.Realm, "models": k.Models,
		"accounts":          k.Accounts,
		"mistral_scope":     k.MistralScope,
		"concurrency_limit": k.ConcurrencyLimit, "tps_limit": k.TPSLimit,
		"enabled": k.Enabled, "debug": k.Debug, "created_at": k.CreatedAt,
		"deleted_at": k.DeletedAt, "deleted": k.DeletedAt != "",
	}
}

var switchNames = []string{
	"auto_switch_product", "egress_backoff_enabled", "free_model_credit_fallback", "enable_anthropic_messages",
	"auth_disabled", "remaining_priority_enabled", "local_web_tools", "update_check_enabled",
	"daily_chat_web", "daily_chat_web_retry", "filter_models_by_key", "models_only_available",
	"mistral_auto_switch_channel", "vibe_studio_fallback",
}

func (s *Settings) snapshot() map[string]any {
	d := s.Store.View()
	keys := []map[string]any{}
	for _, k := range s.Store.APIKeys(true) {
		keys = append(keys, keyView(k))
	}
	switches := map[string]bool{}
	for _, n := range switchNames {
		b, ok := d[n].(bool)
		if !ok && strings.HasPrefix(n, "daily_chat_web") {
			b = true // the web leg and its retry default to on
		}
		switches[n] = b
	}
	switches["vibe_studio_fallback"] = s.Store.VibeStudioFallback()
	up := s.Store.UpstreamConfig()
	slots := s.Store.ProxySlots()
	if slots == nil {
		slots = []settings.ProxySlot{}
	}
	slotCounts := map[string]int{}
	if s.Pool != nil {
		for _, a := range s.Pool.All() {
			if a != nil {
				if sl := a.Record().ProxySlot; sl != "" {
					slotCounts[sl]++
				}
			}
		}
	}
	customChannels := s.Store.CustomChannels()
	if customChannels == nil {
		customChannels = []settings.CustomChannel{}
	}
	promptCfg := s.Store.PromptConfig()
	sanitizeByRealm := promptCfg.SanitizeByRealm
	if sanitizeByRealm == nil {
		sanitizeByRealm = map[string]string{}
	}
	promptRules := promptCfg.Rules
	if promptRules == nil {
		promptRules = []settings.PromptRule{}
	}
	globalFallback := s.globalInflightFallback()
	inflightOverrides := s.Store.ChannelInflight()
	inflightEffective := map[string]int{
		"global": s.Store.EffectiveGlobalInflight(globalFallback),
	}
	inflightDefaults := map[string]int{
		"global": settings.BuiltInDefaultInflight("global", globalFallback),
	}
	for _, r := range realm.AllRealms() {
		inflightEffective[r] = s.Store.EffectiveChannelInflight(r, globalFallback)
		inflightDefaults[r] = settings.BuiltInDefaultInflight(r, globalFallback)
	}
	out := map[string]any{
		"realm":            map[string]any{"current": s.Realm.Get(), "options": realm.AllRealms()},
		"custom_channels":  customChannels,
		"runtime":          s.Store.RuntimeConfig(),
		"runtime_defaults": s.Store.RuntimeDefaults(),
		"redis_connected":  s.HasRedis,
		"channel_inflight": map[string]any{
			"overrides": inflightOverrides,
			"effective": inflightEffective,
			"defaults":  inflightDefaults,
		},
		"keys":                 keys,
		"auth_required":        !s.Store.AuthDisabled() && len(s.Store.APIKeys(false)) > 0,
		"limits":               s.Store.Limits(),
		"switches":             switches,
		"auto_switch_products": s.Store.AutoSwitchProducts(),
		"upstream": map[string]any{
			"header_timeout_seconds": int(up.HeaderTimeout.Seconds()), "idle_timeout_seconds": int(up.IdleTimeout.Seconds()),
			"codearts_history_limit_mib":          up.CodeArtsHistoryLimitMiB,
			"raccoon_history_limit_mib":           up.RaccoonHistoryLimitMiB,
			"mistral_history_limit_mib":           up.MistralHistoryLimitMiB,
			"mistral_h2_enabled":                  up.MistralH2Enabled,
			"mistral_h2_conns":                    up.MistralH2Conns,
			"raccoon_deepseek_min_max_tokens":     up.RaccoonDeepSeekMinMaxTokens,
			"raccoon_deepseek_default_low_effort": up.RaccoonDeepSeekDefaultLowEffort,
			"device_token_set":                    up.DeviceToken != "", "device_token_file": up.DeviceTokenFile,
		},
		"prompt": map[string]any{
			"mode":              promptCfg.Mode,
			"file":              promptCfg.File,
			"content":           promptCfg.Content,
			"sanitize":          promptCfg.Sanitize,
			"sanitize_by_realm": sanitizeByRealm,
			"rules":             promptRules,
			// Lightweight preset metadata (id/name/group/description) only so
			// GET/PATCH /api/v2/settings stays ~3 KB instead of re-sending
			// ~155 KB of built-in markdown bodies on every load/save. Full
			// bodies are lazy-loaded via GET /api/v2/settings/prompt-presets.
			"presets": promptPresetSummaries(),
		},
		"credits_refresh_hours":   s.Store.CreditsRefreshHours(),
		"proxy_slots":             slots,
		"proxy_slot_counts":       slotCounts,
		"window_probe":            s.Store.WindowProbe(),
		"quota_scan_models":       s.Store.QuotaScanModels(),
		"banned_models":           s.Store.BannedModels(),
		"banned_substring":        s.Store.BannedSubstring(),
		"daily_chat_web_attempts": s.Store.DailyChatWebAttempts(),
		"daily_chat_web_timeout":  s.Store.DailyChatWebTimeout(),
		"ops_concurrency":         s.Store.OpsConcurrency(),
		"ops_interval_ms":         s.Store.OpsIntervalMS(),
		"output_tps_limit":        s.Store.OutputTPSLimit(),
		"model_aliases":           s.Store.ModelAliases(),
		"models_only_available":   s.Store.ModelsOnlyAvailable(),
		"model_fallbacks":         s.Store.ModelFallbacks(),
		// answer_retry: re-ask a request whose answer came back as a short
		// apology instead of a deliverable (internal/answerretry). Scoped by
		// channel and model like the prompt rules.
		"answer_retry": s.Store.AnswerRetryConfig(),
	}
	// The pool is the live authority for the mistral budget fallback: report
	// what it will actually do, not only what the file says.
	if s.Pool != nil {
		out["mistral_auto_switch"] = s.Pool.MistralAutoSwitchEnabled()
	}
	if s.Catalog != nil {
		// The mistral catalogue is per key, not a console document: report it in
		// the same list so the settings page shows every channel in one place.
		// Count is the union of the shipped presets and the ids the pool's keys
		// discovered.
		status := s.Catalog.Status()
		models, fetched := s.mistralCatalogue()
		source := "bundled"
		if fetched > 0 {
			source = "remote"
		}
		status = append(status, catalog.Status{
			Realm: realm.Mistral, Source: source, FetchedAt: float64(fetched), Count: len(models),
		})
		status = append(status, catalog.Status{
			Realm: realm.GoogleAIPlan, Source: realm.GoogleAIPlan, FetchedAt: 0, Count: len(googleai.ReleaseModels),
		})
		for _, ch := range customChannels {
			src := "custom"
			if ch.ModelsFetchedAt == 0 && len(ch.Models) == 0 {
				src = "not built yet"
			}
			status = append(status, catalog.Status{
				Realm: ch.ID, Source: src, FetchedAt: float64(ch.ModelsFetchedAt), Count: len(ch.Models),
			})
		}
		out["catalog"] = status
	}
	upView := out["upstream"].(map[string]any)
	for _, channel := range realm.AllRealms() {
		mib, tokens, report := s.Store.HistoryLimits(channel)
		upView[channel+"_history_limit_mib"] = mib
		upView[channel+"_history_limit_tokens"] = tokens
		upView["history_report_removed_tokens"] = report
	}
	return out
}

func (s *Settings) get(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.snapshot())
}

// models serves the panel's model catalogue without requiring an API key: the
// console is already behind panel auth, and /v1/models itself stays key-gated.
func (s *Settings) models(w http.ResponseWriter, r *http.Request) {
	realmName := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("realm")))
	if !realm.Valid(realmName) {
		realmName = s.Realm.Get()
	}
	// Huawei and SenseTime describe their own models; the WorkBuddy catalogue
	// must never answer for them (it used to, because this handler only knew
	// intl/cn and silently fell back to the panel's current exit).
	switch {
	case realm.IsCodeArts(realmName):
		models, fetched := s.channelCatalogue(realmName)
		s.attachModelPrices(models)
		writeJSON(w, http.StatusOK, map[string]any{
			"realm": realmName, "source": "codearts", "fetched_at": fetched, "models": models,
			"accounts": s.channelAccounts(realmName),
		})
		return
	case realm.IsRaccoon(realmName):
		models, fetched := s.channelCatalogue(realmName)
		s.attachModelPrices(models)
		writeJSON(w, http.StatusOK, map[string]any{
			"realm": realmName, "source": "raccoon", "fetched_at": fetched, "models": models,
			"accounts": s.channelAccounts(realmName),
		})
		return
	case realm.IsMistral(realmName):
		models, fetched := s.mistralCatalogue()
		s.attachModelPrices(models)
		writeJSON(w, http.StatusOK, map[string]any{
			"realm": realmName, "source": "mistral", "fetched_at": fetched, "models": models,
			"accounts": s.channelAccounts(realmName),
		})
		return
	case realmName == realm.MistralVibe:
		s.vibeModels(w, r, false)
		return
	case realm.IsGoogleAIPlan(realmName):
		models := make([]any, 0, len(googleai.ReleaseModels))
		for _, m := range googleai.ReleaseModels {
			models = append(models, map[string]any{
				"id":       m.ID,
				"object":   "model",
				"name":     m.DisplayName,
				"owned_by": realm.GoogleAIPlan,
			})
		}
		s.attachModelPrices(models)
		writeJSON(w, http.StatusOK, map[string]any{
			"realm": realmName, "source": realm.GoogleAIPlan, "fetched_at": 0, "models": models,
			"accounts": s.channelAccounts(realmName),
		})
		return
	case realm.IsCustom(realmName):
		models, fetched := s.customCatalogue(realmName)
		s.attachModelPrices(models)
		writeJSON(w, http.StatusOK, map[string]any{
			"realm": realmName, "source": "custom", "fetched_at": fetched, "models": models,
			"accounts": s.channelAccounts(realmName),
		})
		return
	}
	if s.Catalog == nil {
		writeErr(w, http.StatusServiceUnavailable, "模型目录不可用")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	entries, meta := s.Catalog.Entries(ctx, realmName)
	models := make([]any, 0, len(entries))
	for _, e := range entries {
		raw, err := jsonx.Marshal(e)
		if err != nil {
			continue
		}
		var v any
		if json.Unmarshal(raw, &v) == nil {
			models = append(models, v)
		}
	}
	s.attachModelPrices(models)
	writeJSON(w, http.StatusOK, map[string]any{
		"realm": realmName, "source": meta.Source, "fetched_at": meta.FetchedAt, "models": models,
	})
}

// channelAccounts lets the panel distinguish missing accounts from an empty
// or unavailable catalogue.
func (s *Settings) channelAccounts(rl string) int {
	if s.Pool == nil {
		return 0
	}
	n := 0
	for _, acc := range s.Pool.All() {
		if acc != nil && acc.Realm == rl {
			n++
		}
	}
	return n
}

// channelCatalogue renders the panel's model table for a non-WorkBuddy channel
// from what its accounts declare. The raccoon channel stores per-model metadata
// (context window, capabilities, multiplier) at discovery time; CodeArts only
// stores ids, so its rows carry the id and a capability default.
func (s *Settings) channelCatalogue(rl string) ([]any, int64) {
	seen := map[string]bool{}
	out := make([]any, 0, 16)
	var fetched int64
	add := func(entry map[string]any) {
		id, _ := entry["id"].(string)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, entry)
	}
	addRaccoonModel := func(m raccoon.Model) {
		if m.Kind == "image" || raccoon.IsImageModel(m.ID) || !m.Visible {
			return
		}
		entry := map[string]any{
			"id": m.ID, "name": m.Name, "description": m.Description,
			"context_length":      m.ContextWindow,
			"max_output_tokens":   m.MaxTokens,
			"supports_vision":     m.SupportsImage,
			"supports_tool_calls": true,
			"supports_reasoning":  m.SupportsThinking,
			"reasoning_efforts":   effortLevels(m),
		}
		if m.Multiplier > 0 {
			entry["multiplier"] = m.Multiplier
		}
		add(entry)
	}
	snapshot := map[string]raccoon.Model{}
	if realm.IsRaccoon(rl) {
		for _, m := range raccoon.FallbackModels() {
			snapshot[strings.ToLower(m.ID)] = m
		}
	}
	var raccoonFresh, raccoonDiscovered bool
	now := time.Now()
	if s.Pool != nil {
		for _, acc := range s.Pool.All() {
			if acc == nil || acc.Realm != rl {
				continue
			}
			rec := acc.Record()
			if realm.IsRaccoon(rl) {
				if at := raccoon.ModelsDiscoveredAt(rec); at > fetched {
					fetched = at
				}
				if raccoon.CatalogueDiscovered(rec) {
					raccoonDiscovered = true
				} else if acc.Enabled() && raccoon.AccessUsable(rec, now) {
					raccoonFresh = true
				}
				metadata := make(map[string]raccoon.Model)
				for _, m := range raccoon.MetaOfRecord(rec) {
					metadata[strings.ToLower(m.ID)] = m
				}
				for _, id := range raccoon.PublicModelsOfRecord(rec) {
					if m, ok := metadata[strings.ToLower(id)]; ok {
						addRaccoonModel(m)
						continue
					}
					if m, ok := snapshot[strings.ToLower(id)]; ok {
						addRaccoonModel(m)
						continue
					}
					addRaccoonModel(raccoon.Model{ID: id, Name: id, Visible: true, Kind: "chat",
						SupportsThinking: raccoon.SupportsThinking(id)})
				}
				continue
			}
			// CodeArts stores display metadata alongside the ids; use it when the
			// record has it (older records only carry ids).
			metaByID := map[string]map[string]any{}
			if raw, ok := codearts.Extra(rec)["models_meta"].([]any); ok {
				for _, item := range raw {
					m, ok := item.(map[string]any)
					if !ok {
						continue
					}
					if id, _ := m["id"].(string); id != "" {
						metaByID[id] = m
					}
				}
			}
			for _, id := range codearts.ModelsOf(rec) {
				entry := map[string]any{"id": id, "name": id, "supports_tool_calls": true}
				if names, ok := codearts.Extra(rec)["model_names"].(map[string]any); ok {
					if name, _ := names[id].(string); name != "" {
						entry["name"] = name
					}
				}
				if m := metaByID[id]; m != nil {
					if name, _ := m["name"].(string); name != "" {
						entry["name"] = name
					}
					if desc, _ := m["description"].(string); desc != "" {
						entry["description"] = desc
					}
					if n, ok := asInt64(m["context_window"]); ok && n > 0 {
						entry["context_length"] = n
					}
					if n, ok := asInt64(m["max_tokens"]); ok && n > 0 {
						entry["max_output_tokens"] = n
					}
					if b, _ := m["benefit"].(bool); b {
						entry["benefit"] = true
					}
				}
				add(entry)
			}
		}
	}
	if len(out) == 0 && raccoonFresh && !raccoonDiscovered {
		for _, m := range raccoon.FallbackModels() {
			addRaccoonModel(m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := out[i].(map[string]any)["id"].(string)
		b, _ := out[j].(map[string]any)["id"].(string)
		return a < b
	})
	return out, fetched
}

// mistralCatalogue renders the mistral channel's model table: the shipped
// presets (context window, max output, thinking ladder, price) plus every id a
// pool key discovered. Nothing is invented -- an id with no preset reports the
// prefix completion instead of a zero limit.
func (s *Settings) mistralCatalogue() ([]any, int64) {
	seen := map[string]bool{}
	out := make([]any, 0, 24)
	var fetched int64
	add := func(id string) {
		id = mistral.Canonical(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		p := mistral.CompleteModel(id)
		entry := map[string]any{
			"id": id, "name": p.Name,
			"context_length":      p.ContextWindow,
			"max_output_tokens":   p.MaxTokens,
			"supports_vision":     len(p.Input) > 1,
			"supports_tool_calls": true,
			"supports_reasoning":  len(p.Efforts) > 0,
			"reasoning_efforts":   append([]string(nil), p.Efforts...),
		}
		if len(p.Efforts) == 0 {
			if mistral.NoThinkingKnob(id) {
				entry["reasoning_mode"] = "unsupported"
			} else {
				entry["reasoning_mode"] = "passthrough"
			}
		}
		if price, ok := mistral.PriceFor(id); ok {
			entry["price_usd_per_mtok"] = map[string]any{"in": price.In, "out": price.Out, "cached": price.Cached}
		}
		out = append(out, entry)
	}
	for _, p := range mistral.DefaultModels() {
		add(p.ID)
	}
	if s.Pool != nil {
		for _, acc := range s.Pool.All() {
			if acc == nil || !realm.IsMistral(acc.Realm) {
				continue
			}
			rec := acc.Record()
			for _, id := range mistral.ModelsDiscovered(rec) {
				add(id)
			}
			if at := mistral.ModelsDiscoveredAt(rec); at.Unix() > fetched {
				fetched = at.Unix()
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := out[i].(map[string]any)["id"].(string)
		b, _ := out[j].(map[string]any)["id"].(string)
		return a < b
	})
	return out, fetched
}

func (s *Settings) customCatalogue(rl string) ([]any, int64) {
	ch, ok := s.Store.CustomChannel(rl)
	if !ok {
		return []any{}, 0
	}
	out := make([]any, 0, len(ch.Models))
	for _, m := range ch.Models {
		entry := map[string]any{
			"id":                         m.ID,
			"name":                       m.Name,
			"supports_tool_calls":        true,
			"supports_vision":            m.Vision,
			"reasoning_mode":             "passthrough",
			"max_request_images":         ch.MaxImagesFor(m.ID),
			"channel_default_max_images": ch.MaxRequestImages,
		}
		for mk, mv := range ch.ModelMaxImages {
			if strings.EqualFold(strings.TrimSpace(mk), m.ID) {
				entry["model_max_images"] = mv
				break
			}
		}
		if m.ContextWindow > 0 {
			entry["context_length"] = m.ContextWindow
		}
		if m.MaxOutput > 0 {
			entry["max_output_tokens"] = m.MaxOutput
		}
		out = append(out, entry)
	}
	return out, ch.ModelsFetchedAt
}

// attachModelPrices enriches model rows with resolved pricing (custom policy
// overrides take precedence over OpenRouter / built-in presets).
func (s *Settings) attachModelPrices(models []any) {
	if s.Pricing == nil {
		return
	}
	policies := s.Pricing.Policies()
	for _, raw := range models {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		id, _ := m["id"].(string)
		if id == "" {
			continue
		}
		if pol, has := policies[id]; has {
			m["price_policy"] = pol
			if pol.Mode == "ignore" {
				delete(m, "price_usd_per_mtok")
				m["price_source"] = "ignore"
				continue
			}
		}
		if p, src, ok := s.Pricing.Price(id); ok {
			if src == "policy" || m["price_usd_per_mtok"] == nil {
				m["price_usd_per_mtok"] = map[string]any{
					"in":          p.Input,
					"out":         p.Output,
					"cached":      p.CacheRead,
					"cache_write": p.CacheWrite,
				}
				m["price_source"] = src
			} else if _, has := m["price_source"]; !has {
				m["price_source"] = "preset"
			}
		} else if m["price_usd_per_mtok"] != nil {
			m["price_source"] = "preset"
		}
	}
}

// applyRuntime pushes settings that the pool, scheduler, upstream or guards cache into them.
func (s *Settings) applyRuntime() {
	var slots []pool.ProxySlot
	for _, sl := range s.Store.ProxySlots() {
		slots = append(slots, pool.ProxySlot{ID: sl.ID, URL: sl.URL, Enabled: sl.Enabled})
	}
	rc := s.Store.RuntimeConfig()
	ov := s.Store.RuntimeOverrides()
	hasDefaults := s.Store.HasRuntimeDefaults()
	if s.Pool != nil {
		if hasDefaults || ov.SchedTopK != nil {
			s.Pool.SetTopK(rc.SchedTopK)
		}
		s.Pool.ApplyProxySlots(slots)
		s.Pool.RefreshInflight()
	}
	if s.Sched != nil {
		if hasDefaults || ov.StickyEscapeTTFTMS != nil || ov.StickyEscapeErrorRate != nil {
			s.Sched.SetEscapeThresholds(time.Duration(rc.StickyEscapeTTFTMS)*time.Millisecond, rc.StickyEscapeErrorRate)
		}
	}
	if s.Guards != nil {
		s.Guards.Apply(true)
	}
	if s.Up != nil {
		s.Up.SetStandardH2Shards(s.Store.UpstreamConfig().EffectiveMistralH2Shards())
	}
}

type settingsPatch struct {
	Realm                *string                `json:"realm"`
	Switches             map[string]bool        `json:"switches"`
	AutoSwitchProducts   *[]string              `json:"auto_switch_products"`
	Upstream             map[string]any         `json:"upstream"`
	Runtime              map[string]any         `json:"runtime"`
	Prompt               map[string]any         `json:"prompt"`
	CreditsRefreshHours  *float64               `json:"credits_refresh_hours"`
	Limits               map[string]limitChange `json:"limits"`
	WindowProbe          *bool                  `json:"window_probe"`
	QuotaScanModels      *[]string              `json:"quota_scan_models"`
	BannedModels         *[]string              `json:"banned_models"`
	BannedSubstring      *string                `json:"banned_substring"`
	DailyChatWebAttempts *int                   `json:"daily_chat_web_attempts"`
	DailyChatWebTimeout  *int                   `json:"daily_chat_web_timeout"`
	OpsConcurrency       *int                   `json:"ops_concurrency"`
	OpsIntervalMS        *int                   `json:"ops_interval_ms"`
	OutputTPSLimit       *float64               `json:"output_tps_limit"`
	ModelAliases         *map[string]string     `json:"model_aliases"`
	ModelsOnlyAvailable  *bool                  `json:"models_only_available"`
	ModelFallbacks       *map[string][]string   `json:"model_fallbacks"`
	ChannelInflight      map[string]*int        `json:"channel_inflight"`
	// AnswerRetry carries the refusal-retry defaults and scoped overrides.
	AnswerRetry map[string]any `json:"answer_retry"`
}

type limitChange struct {
	Global *json.Number `json:"global"`
	Intl   *json.Number `json:"intl"`
	CN     *json.Number `json:"cn"`
	// Clear lists realm overrides to reset to "inherit".
	Clear []string `json:"clear"`
}

func (s *Settings) patch(w http.ResponseWriter, r *http.Request) {
	var p settingsPatch
	if !decode(w, r, &p) {
		return
	}
	fail := func(err error) { writeErr(w, http.StatusBadRequest, err.Error()) }
	if p.Realm != nil && !s.Realm.Set(*p.Realm) {
		writeErr(w, http.StatusBadRequest, "realm must be a valid built-in or custom channel, and the switch must be persisted")
		return
	}
	for k, v := range p.Switches {
		if err := s.Store.SetSwitch(k, v); err != nil {
			fail(err)
			return
		}
		// The mistral budget fallback lives in the pool, which the gateway
		// reads per request; mirror the stored flag into it so a flip applies
		// without a restart.
		if k == "mistral_auto_switch_channel" && s.Pool != nil {
			s.Pool.SetMistralAutoSwitch(v)
		}
	}
	if p.AutoSwitchProducts != nil {
		if _, err := s.Store.SetAutoSwitchProducts(*p.AutoSwitchProducts); err != nil {
			fail(err)
			return
		}
	}
	if p.Upstream != nil {
		if _, err := s.Store.SetUpstream(p.Upstream); err != nil {
			fail(err)
			return
		}
	}
	if p.Runtime != nil {
		if _, err := s.Store.SetRuntime(p.Runtime); err != nil {
			fail(err)
			return
		}
	}
	if p.Prompt != nil {
		if _, err := s.Store.SetPrompt(p.Prompt); err != nil {
			fail(err)
			return
		}
	}
	if p.CreditsRefreshHours != nil {
		if err := s.Store.SetCreditsRefreshHours(*p.CreditsRefreshHours); err != nil {
			fail(err)
			return
		}
	}
	if p.WindowProbe != nil {
		if err := s.Store.SetWindowProbe(*p.WindowProbe); err != nil {
			fail(err)
			return
		}
	}
	if p.QuotaScanModels != nil {
		if _, err := s.Store.SetQuotaScanModels(*p.QuotaScanModels); err != nil {
			fail(err)
			return
		}
	}
	if p.BannedModels != nil {
		if _, err := s.Store.SetBannedModels(*p.BannedModels); err != nil {
			fail(err)
			return
		}
	}
	if p.BannedSubstring != nil {
		if err := s.Store.SetBannedSubstring(*p.BannedSubstring); err != nil {
			fail(err)
			return
		}
	}
	if p.DailyChatWebAttempts != nil {
		if err := s.Store.SetDailyChatWebAttempts(*p.DailyChatWebAttempts); err != nil {
			fail(err)
			return
		}
	}
	if p.DailyChatWebTimeout != nil {
		if err := s.Store.SetDailyChatWebTimeout(*p.DailyChatWebTimeout); err != nil {
			fail(err)
			return
		}
	}
	if p.OpsConcurrency != nil {
		if err := s.Store.SetOpsConcurrency(*p.OpsConcurrency); err != nil {
			fail(err)
			return
		}
	}
	if p.OpsIntervalMS != nil {
		if err := s.Store.SetOpsIntervalMS(*p.OpsIntervalMS); err != nil {
			fail(err)
			return
		}
	}
	if p.OutputTPSLimit != nil {
		if err := s.Store.SetOutputTPSLimit(*p.OutputTPSLimit); err != nil {
			fail(err)
			return
		}
	}
	if (p.OpsConcurrency != nil || p.OpsIntervalMS != nil) && s.Ops != nil {
		s.Ops.Configure(s.Store.OpsConcurrency(), time.Duration(s.Store.OpsIntervalMS())*time.Millisecond)
	}
	for key, ch := range p.Limits {
		set := func(scope string, n *json.Number) error {
			if n == nil {
				return nil
			}
			var v *int
			if i, err := n.Int64(); err == nil {
				x := int(i)
				v = &x
			}
			_, err := s.Store.SetLimit(key, scope, v)
			return err
		}
		for scope, n := range map[string]*json.Number{"global": ch.Global, "intl": ch.Intl, "cn": ch.CN} {
			if err := set(scope, n); err != nil {
				fail(err)
				return
			}
		}
		for _, scope := range ch.Clear {
			if _, err := s.Store.SetLimit(key, scope, nil); err != nil {
				fail(err)
				return
			}
		}
	}
	if p.ModelAliases != nil {
		if err := s.Store.SetModelAliases(*p.ModelAliases); err != nil {
			fail(err)
			return
		}
	}
	if p.ModelsOnlyAvailable != nil {
		if err := s.Store.SetModelsOnlyAvailable(*p.ModelsOnlyAvailable); err != nil {
			fail(err)
			return
		}
	}
	if p.ModelFallbacks != nil {
		if err := s.Store.SetModelFallbacks(*p.ModelFallbacks); err != nil {
			fail(err)
			return
		}
	}
	if p.AnswerRetry != nil {
		if _, _, err := s.Store.SetAnswerRetryConfig(p.AnswerRetry); err != nil {
			fail(err)
			return
		}
	}
	if p.ChannelInflight != nil {
		if _, err := s.Store.SetChannelInflight(p.ChannelInflight); err != nil {
			fail(err)
			return
		}
	}
	s.applyRuntime()
	writeJSON(w, http.StatusOK, s.snapshot())
}

// ---------------------------------------------------------------- API keys

type keyBody struct {
	Name             *string   `json:"name"`
	Key              *string   `json:"key"`
	Realm            *string   `json:"realm"`
	Models           *[]string `json:"models"`
	Accounts         *[]string `json:"accounts"`
	ConcurrencyLimit *int      `json:"concurrency_limit"`
	TPSLimit         *float64  `json:"tps_limit"`
	Enabled          *bool     `json:"enabled"`
	Debug            *bool     `json:"debug"`
	// MistralScope pins a key to one mistral budget ("vibe" | "studio").
	MistralScope *string `json:"mistral_scope"`
}

func (b keyBody) input() settings.KeyInput {
	return settings.KeyInput{Name: b.Name, Key: b.Key, Realm: b.Realm, Models: b.Models, Accounts: b.Accounts,
		ConcurrencyLimit: b.ConcurrencyLimit, TPSLimit: b.TPSLimit, Enabled: b.Enabled, Debug: b.Debug,
		MistralScope: b.MistralScope}
}

func (s *Settings) createKey(w http.ResponseWriter, r *http.Request) {
	var b keyBody
	if !decode(w, r, &b) {
		return
	}
	k, err := s.Store.CreateKey(b.input())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	v := keyView(k)
	v["key"] = k.Key // shown in full exactly once, here
	writeJSON(w, http.StatusCreated, v)
}

func (s *Settings) updateKey(w http.ResponseWriter, r *http.Request) {
	var b keyBody
	if !decode(w, r, &b) {
		return
	}
	id := r.PathValue("id")
	if err := s.Store.UpdateKey(id, b.input()); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	for _, k := range s.Store.APIKeys(true) {
		if k.ID == id {
			writeJSON(w, http.StatusOK, keyView(k))
			return
		}
	}
	writeErr(w, http.StatusNotFound, "unknown key")
}

func (s *Settings) deleteKey(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteKey(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Settings) revealKey(w http.ResponseWriter, r *http.Request) {
	secret, ok := s.Store.RevealKey(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "unknown or deleted key")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": secret})
}

// ------------------------------------------------------------- proxy slots

func (s *Settings) putSlots(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Slots []settings.ProxySlot `json:"slots"`
	}
	if !decode(w, r, &in) {
		return
	}
	out, err := s.Store.SetProxySlots(in.Slots)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.applyRuntime()
	if out == nil {
		out = []settings.ProxySlot{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"slots": out})
}

// ----------------------------------------------------------------- catalog

func (s *Settings) vibeModels(w http.ResponseWriter, r *http.Request, refresh bool) {
	key := ""
	if s.Pool != nil {
		for _, acc := range s.Pool.All() {
			if acc.Realm == realm.MistralVibe && acc.Enabled() {
				key = acc.Record().AccessToken
				break
			}
		}
	}
	models, err := mistralvibe.Models(r.Context(), key, refresh)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "realm": realm.MistralVibe, "source": realm.MistralVibe, "models": models, "accounts": s.channelAccounts(realm.MistralVibe), "count": len(models)})
}

func (s *Settings) refreshCatalog(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Realm string `json:"realm"`
	}
	if !decode(w, r, &in) {
		return
	}
	// Mistral has no console catalogue: each key reports its own /v1/models, so
	// "refresh" there means asking every key again, exactly like the model
	// page's discover button. Answering with the WorkBuddy pull would be a lie.
	if realm.IsMistral(strings.ToLower(strings.TrimSpace(in.Realm))) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "realm": realm.Mistral,
			"msg": "Mistral 的模型目录来自每把 Key 自己的 /v1/models，请在模型页点「重新发现」",
		})
		return
	}
	if strings.EqualFold(strings.TrimSpace(in.Realm), realm.MistralVibe) {
		s.vibeModels(w, r, true)
		return
	}
	if realm.IsGoogleAIPlan(strings.ToLower(strings.TrimSpace(in.Realm))) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "realm": realm.GoogleAIPlan,
			"msg": "Google AI Ultra 套餐使用固定的官方 per-user quota 模型列表（无需刷新）",
		})
		return
	}
	res := s.Catalog.Refresh(context.WithoutCancel(r.Context()), in.Realm)
	status := http.StatusOK
	if !res.OK {
		status = http.StatusConflict
		if res.Cooldown {
			status = http.StatusTooManyRequests
		}
	}
	writeJSON(w, status, res)
}

func promptPresetSummaries() []settings.PromptPreset {
	full := settings.ListPromptPresets()
	out := make([]settings.PromptPreset, len(full))
	for i, p := range full {
		p.Content = ""
		out[i] = p
	}
	return out
}

func (s *Settings) promptPresets(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, max-age=300")
	writeJSON(w, http.StatusOK, map[string]any{"presets": settings.ListPromptPresets()})
}

// Register adds the routes; wrap applies panel authentication.
func (s *Settings) Register(mux *http.ServeMux, wrap func(http.Handler) http.Handler) {
	h := func(f http.HandlerFunc) http.Handler { return wrap(f) }
	mux.Handle("GET /api/v2/settings", h(s.get))
	mux.Handle("PATCH /api/v2/settings", h(s.patch))
	mux.Handle("GET /api/v2/settings/prompt-presets", h(s.promptPresets))
	mux.Handle("POST /api/v2/keys", h(s.createKey))
	mux.Handle("PATCH /api/v2/keys/{id}", h(s.updateKey))
	mux.Handle("DELETE /api/v2/keys/{id}", h(s.deleteKey))
	mux.Handle("GET /api/v2/keys/{id}/secret", h(s.revealKey))
	mux.Handle("PUT /api/v2/proxy-slots", h(s.putSlots))
	mux.Handle("GET /api/v2/models", h(s.models))
	if s.Catalog != nil {
		mux.Handle("POST /api/v2/catalog/refresh", h(s.refreshCatalog))
	}
}

// effortLevels prefers what the upstream advertises for the model and falls
// back to the per-family mapping the gateway applies when it rewrites the field.
func effortLevels(m raccoon.Model) []string {
	if len(m.Levels) > 0 {
		return m.Levels
	}
	return raccoon.ReasoningLevels(m.ID)
}

// asInt64 reads a JSON number of any shape. The account store decodes with
// UseNumber (to keep Python-compatible big integers), so values coming off disk
// are json.Number while freshly written ones are int64.
func asInt64(v any) (int64, bool) {
	switch t := v.(type) {
	case json.Number:
		n, err := t.Int64()
		return n, err == nil
	case float64:
		return int64(t), true
	case int64:
		return t, true
	case int:
		return int64(t), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		return n, err == nil
	}
	return 0, false
}
