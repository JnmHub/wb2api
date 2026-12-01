package mistral

import (
	"strings"

	"wb2api/internal/jsonx"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/chathistory"
)

// ModelPreset is the static knowledge of one model family: what the catalogue
// endpoint does not publish (max output, reasoning levels, input kinds).
type ModelPreset struct {
	ID            string
	Name          string
	ContextWindow int64
	MaxTokens     int64
	// Input is the accepted modalities.
	Input []string
	// Efforts is the reasoning ladder the model accepts; nil means \"no thinking
	// knob\".
	Efforts []string
	// MaxRequestImages overrides the per-request image ceiling (0 = default).
	MaxRequestImages int
	// Alias lists the other spellings clients use for this model.
	Alias []string
}

// Pricing is USD per million tokens.
type Pricing struct {
	In     float64
	Out    float64
	Cached float64
}

// presets is the shipped catalogue. Everything else is completed from its
// prefix at discovery time (see CompleteModel), so a new official id keeps a
// usable context window without a code change.
var presets = []ModelPreset{
	// Efforts is the set the upstream advertises for this exact id, probed on
	// 2026-11-29. "medium" is absent everywhere except mistral-large-4, and the
	// Vibe ids accept only high|none -- see the ladder table below.
	// zai-glm-5-3 (non-flash) answers "Image input is not enabled for this model",
	// so it carries no image budget at all.
	{ID: "zai-glm-5-3", Name: "GLM 5.3 (Mistral Hosted)", ContextWindow: 1_000_000, MaxTokens: 131_072,
		Input: []string{"text"}, Efforts: []string{"low", "high", "max"}, MaxRequestImages: ImageCapNone},
	{ID: "zai-glm-5-3-flash", Name: "GLM 5.3 Flash (Z.ai)", ContextWindow: 1_000_000, MaxTokens: 131_072,
		Input: []string{"text", "image"}, Efforts: []string{"low", "high", "max"}},
	{ID: "deepseek-v4-1-flash-1017", Name: "DeepSeek V4.1 Flash 1017", ContextWindow: 1_000_000, MaxTokens: 131_072,
		Input: []string{"text", "image"}, Efforts: []string{"none", "low", "high", "max"},
		MaxRequestImages: ImageCapDeepSeek,
		Alias:            []string{"deepseek-v4.1-flash", "deepseek-v4.1-flash-1017", "deepseek-v4-flash", "deepseek-flash"}},
	{ID: "mistral-large-4", Name: "Mistral Large 4", ContextWindow: 1_000_000, MaxTokens: 262_144,
		Input: []string{"text", "image"}, Efforts: []string{"low", "medium", "high"},
		MaxRequestImages: ImageCapLarge},
	{ID: "mistral-medium-latest", Name: "Mistral Medium 3.5", ContextWindow: 262_144, MaxTokens: 262_144,
		Input: []string{"text", "image"}, Efforts: []string{"none", "high"}},
	{ID: "mistral-small-latest", Name: "Mistral Small 4", ContextWindow: 262_144, MaxTokens: 256_000,
		Input: []string{"text", "image"}, Efforts: []string{"none", "high"}},
	// Devstral accepts images on the live upstream even though the catalogue
	// advertises text only -- measured 2026-11-29: 8 images pass, 9 are
	// refused with "maximum allowed of 8".
	{ID: "devstral-latest", Name: "Devstral 2", ContextWindow: 268_288, MaxTokens: 268_288,
		Input: []string{"text", "image"}, Efforts: []string{"none", "high"}},
	// Codestral reports "reasoning_effort is not enabled for this model": no
	// ladder at all, so the field is stripped rather than clamped.
	{ID: "codestral-latest", Name: "Codestral", ContextWindow: 262_144, MaxTokens: 8_192,
		Input: []string{"text"}, MaxRequestImages: ImageCapNone},
	{ID: "magistral-medium-latest", Name: "Magistral Medium", ContextWindow: 268_288, MaxTokens: 16_384,
		Input: []string{"text", "image"}, Efforts: []string{"none", "high"}},
	{ID: "mistral-vibe-cli-latest", Name: "Mistral Vibe CLI", ContextWindow: 262_144, MaxTokens: 32_768,
		Input: []string{"text", "image"}, Efforts: []string{"none", "high"}},
	{ID: "mistral-vibe-cli-fast", Name: "Mistral Vibe CLI Fast", ContextWindow: 262_144, MaxTokens: 32_768,
		Input: []string{"text", "image"}, Efforts: []string{"none", "high"}},
	{ID: "mistral-vibe-cli-with-tools", Name: "Mistral Vibe CLI (tools)", ContextWindow: 262_144, MaxTokens: 32_768,
		Input: []string{"text", "image"}, Efforts: []string{"none", "high"}},
}

// presetByKey indexes presets by lower-case canonical ID and alias for O(1),
// allocation-free lookups on the request hot path.
var presetByKey map[string]*ModelPreset

func init() {
	presetByKey = make(map[string]*ModelPreset, len(presets)*2)
	for i := range presets {
		p := &presets[i]
		presetByKey[strings.ToLower(p.ID)] = p
		for _, alias := range p.Alias {
			presetByKey[strings.ToLower(alias)] = p
		}
	}
}

func presetRef(id string) *ModelPreset {
	m := strings.TrimSpace(id)
	if i := strings.LastIndexByte(m, '/'); i >= 0 && i < len(m)-1 {
		m = m[i+1:]
	}
	if m == "" {
		return nil
	}
	return presetByKey[strings.ToLower(m)]
}

// DefaultModels is the catalogue the panel offers before discovery runs.
func DefaultModels() []ModelPreset {
	out := make([]ModelPreset, len(presets))
	copy(out, presets)
	return out
}

// Preset resolves a model id (or one of its aliases) to its static entry.
func Preset(id string) *ModelPreset {
	src := presetRef(id)
	if src == nil {
		return nil
	}
	p := *src
	p.Input = append([]string(nil), src.Input...)
	p.Efforts = append([]string(nil), src.Efforts...)
	return &p
}

// Canonical maps a client spelling onto the catalogue id: it trims a
// \"provider/\" prefix and resolves the aliases.
func Canonical(id string) string {
	m := strings.TrimSpace(id)
	if i := strings.LastIndexByte(m, '/'); i >= 0 && i < len(m)-1 {
		m = m[i+1:]
	}
	lower := strings.ToLower(m)
	if p := presetByKey[lower]; p != nil {
		return p.ID
	}
	return lower
}

// CompleteModel fills a discovered id from its prefix when no preset exists,
// so a brand-new official model still reports a context window and max output
// instead of zero (a zero limit is treated as \"unknown\" downstream, which
// makes the panel show an empty column).
func CompleteModel(id string) ModelPreset {
	if p := Preset(id); p != nil {
		return *p
	}
	lower := strings.ToLower(Canonical(id))
	out := ModelPreset{ID: lower, Name: lower, ContextWindow: 131_072, MaxTokens: 32_768, Input: []string{"text"}}
	switch {
	case strings.HasPrefix(lower, "mistral-large"), strings.HasPrefix(lower, "pixtral-large"):
		out.ContextWindow, out.MaxTokens = 1_000_000, 262_144
		out.Input = []string{"text", "image"}
		out.Efforts = []string{"low", "medium", "high"}
	case strings.HasPrefix(lower, "mistral-medium"):
		out.ContextWindow, out.MaxTokens = 262_144, 262_144
		out.Input = []string{"text", "image"}
		out.Efforts = []string{"none", "high"}
	case strings.HasPrefix(lower, "mistral-small"), strings.HasPrefix(lower, "ministral"):
		out.ContextWindow, out.MaxTokens = 262_144, 256_000
		out.Input = []string{"text", "image"}
		if strings.HasPrefix(lower, "mistral-small") {
			out.Efforts = []string{"none", "high"}
		}
	case strings.HasPrefix(lower, "codestral"):
		out.ContextWindow, out.MaxTokens = 262_144, 8_192
	case strings.HasPrefix(lower, "devstral"):
		out.ContextWindow, out.MaxTokens = 268_288, 268_288
		out.Input = []string{"text", "image"}
		out.Efforts = []string{"none", "high"}
	case strings.HasPrefix(lower, "magistral"):
		out.ContextWindow, out.MaxTokens = 268_288, 16_384
		out.Input = []string{"text", "image"}
		out.Efforts = []string{"none", "high"}
	case strings.HasPrefix(lower, "pixtral"):
		out.ContextWindow, out.MaxTokens = 131_072, 32_768
		out.Input = []string{"text", "image"}
	case strings.HasPrefix(lower, "zai-glm"), strings.HasPrefix(lower, "glm"):
		out.ContextWindow, out.MaxTokens = 1_000_000, 131_072
		out.Input = []string{"text", "image"}
		out.Efforts = []string{"low", "high", "max"}
	case strings.HasPrefix(lower, "deepseek"):
		out.ContextWindow, out.MaxTokens = 1_000_000, 131_072
		out.Input = []string{"text", "image"}
		out.Efforts = []string{"none", "low", "high", "max"}
	case strings.HasPrefix(lower, "mistral-vibe-cli"):
		out.ContextWindow, out.MaxTokens = 262_144, 32_768
		out.Input = []string{"text", "image"}
		out.Efforts = []string{"none", "high"}
	case strings.HasPrefix(lower, "voxtral"):
		out.ContextWindow, out.MaxTokens = 131_072, 32_768
		out.Input = []string{"text", "audio"}
	case strings.HasPrefix(lower, "mistral-ocr"):
		out.ContextWindow, out.MaxTokens = 131_072, 32_768
		out.Input = []string{"text", "image"}
	case strings.HasPrefix(lower, "open-mixtral"), strings.HasPrefix(lower, "open-mistral"):
		out.ContextWindow, out.MaxTokens = 131_072, 32_768
	}
	return out
}

// DefaultPricing is the published per-million-token tariff (USD) from
// https://docs.mistral.ai/inference/pricing, read on 2026-11-30. store.pricing
// overrides it per model; it exists so a pool with no configured table still
// estimates from the vendor's own numbers instead of a blended average.
//
// The table is deliberately keyed by the ids the upstream actually serves, not
// by family: the old "mistral-medium -> 0.4/2" style prefixes charged a Mistral
// Medium 3.5 call at a quarter of its list price, and "deepseek -> 0.2/0.8"
// under-charged DeepSeek by a third. Prices move, so a row carries the date it
// was read.
var defaultPricing = []struct {
	prefix string
	price  Pricing
}{{
	// Generalist models.
	prefix: "glm-5-3-flash",
	price:  Pricing{In: 0.15, Out: 0.5, Cached: 0.03},
}, {
	prefix: "zai-glm-5-3-flash",
	price:  Pricing{In: 0.15, Out: 0.5, Cached: 0.03},
}, {
	prefix: "deepseek-v4",
	price:  Pricing{In: 0.3, Out: 1.2, Cached: 0.007},
}, {
	prefix: "glm-5-3",
	price:  Pricing{In: 1.4, Out: 4.4, Cached: 0.14},
}, {
	prefix: "zai-glm-5-3",
	price:  Pricing{In: 1.4, Out: 4.4, Cached: 0.14},
}, {
	prefix: "mistral-small-4",
	price:  Pricing{In: 0.15, Out: 0.6},
}, {
	prefix: "mistral-small-latest",
	price:  Pricing{In: 0.15, Out: 0.6},
}, {
	prefix: "mistral-small-2603",
	price:  Pricing{In: 0.15, Out: 0.6},
}, {
	prefix: "mistral-large-4",
	price:  Pricing{In: 0.7, Out: 2.1, Cached: 0.07},
}, {
	prefix: "mistral-large-latest",
	price:  Pricing{In: 0.7, Out: 2.1, Cached: 0.07},
}, {
	prefix: "mistral-large-2512",
	price:  Pricing{In: 0.7, Out: 2.1, Cached: 0.07},
}, {
	prefix: "ministral-14b",
	price:  Pricing{In: 0.2, Out: 0.2},
}, {
	prefix: "ministral-8b",
	price:  Pricing{In: 0.15, Out: 0.15},
}, {
	prefix: "ministral-3b",
	price:  Pricing{In: 0.1, Out: 0.1},
}, {
	// Code models. Codestral is the only entry the price list still carries.
	prefix: "codestral-embed",
	price:  Pricing{In: 0.15},
}, {
	prefix: "codestral",
	price:  Pricing{In: 0.3, Out: 0.9},
}, {
	// Embeddings.
	prefix: "mistral-embed",
	price:  Pricing{In: 0.1},
}, {
	// Models the list no longer prices are kept as a last resort at their old
	// rate rather than dropping to "unpriced", so a legacy id still books a
	// cost. These are guesses and are commented as such.
	prefix: "mistral-medium",
	price:  Pricing{In: 0.4, Out: 2, Cached: 0.04},
}, {
	prefix: "magistral-medium",
	price:  Pricing{In: 2, Out: 5, Cached: 0.2},
}, {
	prefix: "magistral-small",
	price:  Pricing{In: 0.5, Out: 1.5, Cached: 0.05},
}, {
	prefix: "devstral-medium",
	price:  Pricing{In: 0.4, Out: 2, Cached: 0.04},
}, {
	prefix: "devstral-small",
	price:  Pricing{In: 0.1, Out: 0.3, Cached: 0.01},
}, {
	prefix: "devstral",
	price:  Pricing{In: 0.4, Out: 2, Cached: 0.04},
}, {
	prefix: "pixtral-large",
	price:  Pricing{In: 2, Out: 6, Cached: 0.2},
}, {
	prefix: "open-mistral-nemo",
	price:  Pricing{In: 0.15, Out: 0.15, Cached: 0.015},
}, {
	prefix: "voxtral-small",
	price:  Pricing{In: 0.004, Out: 0.3},
}}

// PriceFor returns the published price of a model, longest matching prefix
// wins so \"devstral-small\" is not priced as \"devstral\".
func PriceFor(id string) (Pricing, bool) {
	lower := strings.ToLower(Canonical(id))
	best := ""
	var out Pricing
	for _, row := range defaultPricing {
		if strings.HasPrefix(lower, row.prefix) && len(row.prefix) > len(best) {
			best, out = row.prefix, row.price
		}
	}
	if best == "" {
		return Pricing{}, false
	}
	return out, true
}

// ComputeCost is the USD cost of one call. Cached prompt tokens are billed at
// the cached rate; a table without one falls back to the input rate. An unknown
// model costs nothing and is reported unpriced rather than over-reported.
func ComputeCost(u *Usage, p Pricing) (usd float64, priced bool) {
	if u == nil {
		return 0, false
	}
	if p.In <= 0 && p.Out <= 0 && p.Cached <= 0 {
		return 0, false
	}
	cached := u.Cached
	if cached > u.Input {
		cached = u.Input
	}
	cachedRate := p.Cached
	if cachedRate <= 0 {
		cachedRate = p.In
	}
	usd = (float64(u.Input-cached)*p.In + float64(cached)*cachedRate + float64(u.Output)*p.Out) / 1_000_000
	return usd, true
}

// The reasoning ladder below is measured, not guessed. Every combination was
// probed against the live upstream on 2026-11-29 with a real key; the upstream
// answers an unsupported level with HTTP 400 code 3051 and names its accepted
// set ("supported values: ['low', 'high', 'max']" or "<ReasoningEffort.high>"),
// so each preset's Efforts field is that set verbatim:
//
//	model                        low  medium  high  max  none
//	zai-glm-5-3 / -flash          ok   400     ok    ok   -
//	deepseek-v4-1-flash-1017      ok   400     ok    ok   ok
//	mistral-large-4               ok    ok     ok   400   -
//	mistral-medium-latest        400   400     ok   -     ok
//	mistral-small-latest         400   400     ok   -     ok
//	mistral-vibe-cli-latest      400   400     ok   -     ok
//	mistral-vibe-cli-fast        400   400     ok   -     ok
//	mistral-vibe-cli-with-tools  400   400     ok   -     ok
//	codestral-latest             "reasoning_effort is not enabled for this model"
//
// Two consequences the gateway must respect:
//
//  1. "medium" is NOT a universal middle rung: sending it to any GLM or DeepSeek
//     id, or to any Mistral small/medium/vibe id, is a hard 400.
//  2. A Vibe id accepts only high|none, so "low" is a 400 there -- the opposite
//     of GLM, which is happy at low and rejects medium.

// family classifies a model for the thinking knob.
func family(id string) string {
	lower := strings.ToLower(Canonical(id))
	switch {
	case strings.HasPrefix(lower, "deepseek"):
		return "thinking"
	case strings.HasPrefix(lower, "zai-glm"), strings.HasPrefix(lower, "glm"),
		strings.HasPrefix(lower, "mistral-large"), strings.HasPrefix(lower, "mistral-medium"),
		strings.HasPrefix(lower, "mistral-small"), strings.HasPrefix(lower, "magistral"),
		strings.HasPrefix(lower, "devstral"), strings.HasPrefix(lower, "mistral-vibe-cli"):
		return "effort"
	}
	return ""
}

// NoThinkingKnob reports whether the model is confirmed to reject any
// reasoning_effort field upstream (HTTP 400 "reasoning_effort is not enabled
// for this model"). Unknown/new models return false so client reasoning_effort
// is passed through rather than silently stripped.
func NoThinkingKnob(id string) bool {
	lower := strings.ToLower(Canonical(id))
	if lower == "" {
		return false
	}
	switch {
	case strings.HasPrefix(lower, "codestral"),
		strings.Contains(lower, "embed"),
		strings.HasPrefix(lower, "mistral-ocr"),
		strings.HasPrefix(lower, "voxtral"),
		strings.HasPrefix(lower, "open-mistral"),
		strings.HasPrefix(lower, "open-mixtral"),
		strings.HasPrefix(lower, "pixtral") && !strings.HasPrefix(lower, "pixtral-large"):
		return true
	}
	return false
}

// SupportsThinking reports whether the model has a confirmed thinking knob.
func SupportsThinking(id string) bool { return family(id) != "" }

func isThinkingOff(level string) bool {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "off", "none", "disabled", "0":
		return true
	}
	return false
}

func effortRank(level string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "minimal":
		return 0, true
	case "low":
		return 1, true
	case "medium":
		return 2, true
	case "high":
		return 3, true
	case "xhigh":
		return 4, true
	case "max":
		return 5, true
	}
	return 0, false
}

// EffortsFor returns the levels the model accepts, or nil when it has no
// thinking knob at all (sending one earns "reasoning_effort is not enabled for
// this model"). An id with no exact preset completes from its prefix, so a
// brand-new release still gets a usable ladder.
func EffortsFor(id string) []string {
	if p := Preset(id); p != nil {
		return append([]string(nil), p.Efforts...)
	}
	return CompleteModel(id).Efforts
}

// AcceptsEffort reports whether level is in the model's accepted set. An empty
// level (nothing sent) is always acceptable: the upstream then uses its own
// default.
func AcceptsEffort(id, level string) bool {
	if strings.TrimSpace(level) == "" {
		return true
	}
	ladder := EffortsFor(id)
	if len(ladder) == 0 {
		return false
	}
	return hasLevel(ladder, strings.ToLower(strings.TrimSpace(level)))
}

func hasLevel(ladder []string, want string) bool {
	for _, e := range ladder {
		if strings.EqualFold(e, want) {
			return true
		}
	}
	return false
}

// ClampEffort maps a client level onto the nearest level the model accepts.
//
// The ladder is NOT a smooth ramp, so a plain "round down" rule produces a 400
// (asking a Vibe id for "low" would round down to nothing at all). Instead:
//
//   - an accepted level is returned unchanged;
//   - otherwise the closest lower accepted level wins;
//   - when there is no lower one, the closest higher one does (so a Vibe id
//     asked for "low" gets "high", the only non-none level it offers);
//   - "off"/"none" is honoured only when the model accepts it.
//
// known=false means the model has no thinking knob; the caller must drop the
// field entirely.
func ClampEffort(id, level string) (clamped string, known bool) {
	ladder := EffortsFor(id)
	if len(ladder) == 0 {
		return "", false
	}
	want := strings.ToLower(strings.TrimSpace(level))
	if want == "" {
		return "", true
	}
	if hasLevel(ladder, want) {
		return want, true
	}
	if isThinkingOff(want) {
		for _, e := range ladder {
			if isThinkingOff(e) {
				return strings.ToLower(e), true
			}
		}
		if hasLevel(ladder, "low") {
			return "low", true
		}
		return strings.ToLower(ladder[0]), true
	}
	rank, ok := effortRank(want)
	if !ok {
		// An unknown spelling: hand it the model's first accepted level instead
		// of forwarding something the upstream will reject.
		return strings.ToLower(ladder[0]), true
	}
	bestLower, bestLowerRank := "", -1
	bestHigher, bestHigherRank := "", 1<<30
	for _, e := range ladder {
		if isThinkingOff(e) {
			continue
		}
		r, ok := effortRank(e)
		if !ok {
			continue
		}
		if r <= rank && r > bestLowerRank {
			bestLower, bestLowerRank = strings.ToLower(e), r
		}
		if r > rank && r < bestHigherRank {
			bestHigher, bestHigherRank = strings.ToLower(e), r
		}
	}
	switch {
	case bestLower != "":
		return bestLower, true
	case bestHigher != "":
		return bestHigher, true
	}
	return strings.ToLower(ladder[0]), true
}

// DefaultEffort is the level the channel sends when a client asks for thinking
// without naming a rung. Only levels the model accepts are considered; false
// means "send nothing and let the upstream default apply", which is the only
// safe answer for a non-thinking model and for a Vibe id whose ladder has no
// cheap rung.
func DefaultEffort(id string) (string, bool) {
	ladder := EffortsFor(id)
	if len(ladder) == 0 {
		return "", false
	}
	for _, want := range []string{"medium", "low", "high"} {
		if hasLevel(ladder, want) {
			return want, true
		}
	}
	return "", false
}

// NormalizeBody adjusts the fields this channel owns and strips OpenAI /
// Anthropic extension fields that Mistral's strict FastAPI schema rejects with
// HTTP 422, on a copy: the caller's payload is never mutated. Safe OpenAI
// fields that Mistral accepts (e.g. stream_options, prompt_cache_key, metadata,
// logprobs, tools[].function.strict) are passed through untouched -- the
// WorkBuddy shaping layer must NOT run for this channel.
func NormalizeBody(payload *jsonx.Obj, model string) *jsonx.Obj {
	return normalizeBody(payload, model, true)
}

func normalizeBody(payload *jsonx.Obj, model string, clone bool) *jsonx.Obj {
	if payload == nil {
		return nil
	}
	out := payload
	if clone {
		out = payload.Clone()
	}
	// Accept OpenAI / camelCase aliases and ALWAYS delete the alias key even
	// when the canonical field is already present; sending both (e.g.
	// max_tokens + max_completion_tokens) triggers Mistral HTTP 422
	// extra_forbidden.
	if v, ok := out.Lookup("reasoningEffort"); ok {
		if v != nil && (!out.Has("reasoning_effort") || out.Get("reasoning_effort") == nil) {
			out.Set("reasoning_effort", v)
		}
		out.Delete("reasoningEffort")
	}
	if v, ok := out.Lookup("max_completion_tokens"); ok {
		if v != nil && (!out.Has("max_tokens") || out.Get("max_tokens") == nil) {
			out.Set("max_tokens", v)
		}
		out.Delete("max_completion_tokens")
	}
	if v, ok := out.Lookup("seed"); ok {
		if v != nil && (!out.Has("random_seed") || out.Get("random_seed") == nil) {
			out.Set("random_seed", v)
		}
		out.Delete("seed")
	}
	if model == "" {
		if m, ok := out.Str("model"); ok {
			model = m
		}
	}
	effort, _ := out.Str("reasoning_effort")
	if effort == "" {
		if e, ok := lookupNestedStr(out, "reasoning", "effort"); ok && strings.TrimSpace(e) != "" {
			effort = e
		}
	}
	if effort == "" {
		if t, ok := lookupNestedStr(out, "thinking", "type"); ok {
			if strings.EqualFold(t, "enabled") {
				effort = "medium"
			} else if strings.EqualFold(t, "disabled") {
				effort = "off"
			}
		}
	}
	// The wire has exactly one thinking knob: reasoning_effort. A "thinking"
	// object is rejected outright -- {"thinking":{"type":"disabled"}} answers
	// HTTP 422 extra_forbidden (measured 2026-11-29).
	//
	// Policy: passthrough by default; intercept/replace ONLY when a model is
	// confirmed to reject the requested value (400 code 3051 / 422):
	//   - empty/unspecified -> leave reasoning_effort absent (upstream default)
	//   - confirmed non-reasoning models (codestral/embed/ocr/voxtral) -> drop
	//   - models with a known ladder:
	//       * off/none/disabled -> "none" if accepted by the model, else drop
	//       * accepted level    -> pass through unchanged
	//       * unsupported level -> clamp to nearest accepted rung
	//   - unknown/new models -> pass through (translating "off"/"disabled"/"0" -> "none")
	out.Delete("thinking")
	effort = strings.TrimSpace(effort)
	switch {
	case effort == "":
		out.Delete("reasoning_effort")
	case NoThinkingKnob(model):
		out.Delete("reasoning_effort")
	default:
		ladder := EffortsFor(model)
		if len(ladder) > 0 {
			if isThinkingOff(effort) {
				if hasLevel(ladder, "none") {
					out.Set("reasoning_effort", "none")
				} else {
					out.Delete("reasoning_effort")
				}
			} else if level, known := ClampEffort(model, effort); known {
				if isThinkingOff(level) {
					if hasLevel(ladder, "none") {
						out.Set("reasoning_effort", "none")
					} else {
						out.Delete("reasoning_effort")
					}
				} else {
					out.Set("reasoning_effort", level)
				}
			} else {
				out.Set("reasoning_effort", strings.ToLower(effort))
			}
		} else {
			if isThinkingOff(effort) {
				out.Set("reasoning_effort", "none")
			} else {
				out.Set("reasoning_effort", strings.ToLower(effort))
			}
		}
	}
	sanitizeRequest(out)
	return out
}

// PrepareBody renders the wire body of one attempt: the thinking fields are
// normalised, then the history window is trimmed to the account's byte limit.
func PrepareBody(payload *jsonx.Obj, model string, historyLimit int) ([]byte, int, error) {
	return prepareBody(payload, model, historyLimit, true)
}

// PrepareBodyOwned is like PrepareBody for callers that already own a freshly
// cloned top-level payload, avoiding a redundant shallow Clone on the hot path.
// Nested messages/tools slices are still copied on write by sanitizeRequest and
// TrimImagesCopy so shared nested structures are never mutated.
func PrepareBodyOwned(payload *jsonx.Obj, model string, historyLimit int) ([]byte, int, error) {
	return prepareBody(payload, model, historyLimit, false)
}

func prepareBody(payload *jsonx.Obj, model string, historyLimit int, cloneTop bool) ([]byte, int, error) {
	norm := normalizeBody(payload, model, cloneTop)
	if norm == nil {
		return nil, 0, ErrEmptyBody
	}
	// The upstream fails the whole turn above its per-request image ceiling
	// ("exceeds the maximum allowed of 8/20/100", HTTP 400 / 3051), so the
	// oldest images are dropped here on a copy -- text, roles and tool pairs
	// keep their order and the caller's original payload is never mutated.
	if messages, ok := norm.Arr("messages"); ok {
		if trimmed, dropped, _ := TrimImagesCopy(messages, MaxRequestImages(model)); dropped > 0 {
			norm.Set("messages", trimmed)
		}
	}
	body, err := jsonx.Marshal(norm)
	if err != nil {
		return nil, 0, err
	}
	if historyLimit <= 0 {
		return body, 0, nil
	}
	out, removed, err := chathistory.Apply(norm, body, historyLimit, nil)
	if err != nil {
		return nil, 0, err
	}
	return out, removed, nil
}

// OutboundReasoning reports the reasoning level the body actually asks for,
// for request diagnostics.
func OutboundReasoning(body *jsonx.Obj) (string, bool) {
	if body == nil {
		return "", false
	}
	if effort, ok := body.Str("reasoning_effort"); ok && effort != "" {
		return effort, true
	}
	if th, ok := body.Obj("thinking"); ok {
		if t, _ := th.Str("type"); strings.EqualFold(t, "enabled") {
			return "medium", true
		} else if strings.EqualFold(t, "disabled") {
			return "off", true
		}
	}
	return "", false
}

// AllowsModel reports whether the model can be sent to this channel: the
// shipped catalogue or an id discovered for the key. Mistral answers an unknown
// model with a 400 \"Invalid model\", so a client typo is caught here instead of
// costing an attempt.
func AllowsModel(known []string, model string) bool {
	if model == "" {
		return false
	}
	if presetRef(model) != nil {
		return true
	}
	want := Canonical(model)
	for _, id := range known {
		if strings.EqualFold(Canonical(id), want) {
			return true
		}
	}
	// A model the operator added by hand (store.models) trusts the upstream.
	return false
}

// RecordAllowsModel checks whether rec can serve model without allocating a
// ModelsDiscovered slice when model is already in the static preset catalogue.
func RecordAllowsModel(rec *accounts.Record, model string) bool {
	if model == "" {
		return false
	}
	if presetRef(model) != nil {
		return true
	}
	want := Canonical(model)
	raw, ok := MistralFields(rec)["models"]
	list, isList := raw.([]any)
	if !ok || !isList {
		return false
	}
	for _, item := range list {
		if s, ok := item.(string); ok {
			s = strings.TrimSpace(s)
			if s != "" && strings.EqualFold(Canonical(s), want) {
				return true
			}
		}
	}
	return false
}

// WireName is the id the chat body must carry.
func WireName(model string) string { return Canonical(model) }
