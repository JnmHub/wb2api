package settings

import (
	"encoding/json"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"wb2api/internal/realm"
)

// Defaults of the "upstream" settings group (identical to the legacy values).
const (
	DefaultHeaderTimeoutSeconds            = 120
	DefaultIdleTimeoutSeconds              = 300
	DefaultRaccoonDeepSeekMinMaxTokens     = 32768
	DefaultRaccoonDeepSeekDefaultLowEffort = true
	DefaultMistralH2Enabled                = true
	DefaultMistralH2Conns                  = 4
	maxMistralH2Conns                      = 64
	maxHistoryLimitMiB                     = 1024
	maxRaccoonDeepSeekMinMaxTokens         = 128000
)

// UpstreamConfig is the "upstream" settings group.
type UpstreamConfig struct {
	HeaderTimeout                   time.Duration
	IdleTimeout                     time.Duration
	CodeArtsHistoryLimitMiB         float64
	RaccoonHistoryLimitMiB          float64
	MistralHistoryLimitMiB          float64
	MistralH2Enabled                bool
	MistralH2Conns                  int
	RaccoonDeepSeekMinMaxTokens     int
	RaccoonDeepSeekDefaultLowEffort bool
	DeviceToken                     string
	DeviceTokenFile                 string
}

// EffectiveMistralH2Shards returns the live HTTP/2 shard count per Mistral key
// (0 = pure HTTP/1.1 parallel Keep-Alive pool; 1..64 = N sharded HTTP/2 pools).
func (c UpstreamConfig) EffectiveMistralH2Shards() int {
	if !c.MistralH2Enabled {
		return 0
	}
	if c.MistralH2Conns < 1 {
		return DefaultMistralH2Conns
	}
	if c.MistralH2Conns > maxMistralH2Conns {
		return maxMistralH2Conns
	}
	return c.MistralH2Conns
}

const (
	codeArtsHistoryLimitKey            = "codearts_history_limit_mib"
	raccoonHistoryLimitKey             = "raccoon_history_limit_mib"
	mistralHistoryLimitKey             = "mistral_history_limit_mib"
	mistralH2EnabledKey                = "mistral_h2_enabled"
	mistralH2ConnsKey                  = "mistral_h2_conns"
	raccoonDeepSeekMinMaxTokensKey     = "raccoon_deepseek_min_max_tokens"
	raccoonDeepSeekDefaultLowEffortKey = "raccoon_deepseek_default_low_effort"
)

func parseMistralH2Conns(v any) (int, bool) {
	switch value := v.(type) {
	case bool, string:
		return 0, false
	case int:
		if value >= 1 && value <= maxMistralH2Conns {
			return value, true
		}
		return 0, false
	case int64:
		if value >= 1 && value <= maxMistralH2Conns {
			return int(value), true
		}
		return 0, false
	default:
		f, ok := numberFloat(v)
		if !ok || f < 1 || f > maxMistralH2Conns || float64(int(f)) != f {
			return 0, false
		}
		return int(f), true
	}
}

func envMistralH2Defaults() (enabled bool, conns int) {
	enabled = DefaultMistralH2Enabled
	conns = DefaultMistralH2Conns
	for _, key := range []string{"WB_MISTRAL_H2_CONNS", "WB_UPSTREAM_H2_CONNS"} {
		if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				if n <= 0 {
					return false, DefaultMistralH2Conns
				}
				if n > maxMistralH2Conns {
					n = maxMistralH2Conns
				}
				return true, n
			}
		}
	}
	return enabled, conns
}

func parseRaccoonMinMaxTokens(v any) (int, bool) {
	switch value := v.(type) {
	case bool, string:
		return 0, false
	case int:
		if value >= 0 && value <= maxRaccoonDeepSeekMinMaxTokens {
			return value, true
		}
		return 0, false
	case int64:
		if value >= 0 && value <= maxRaccoonDeepSeekMinMaxTokens {
			return int(value), true
		}
		return 0, false
	default:
		f, ok := numberFloat(v)
		if !ok || f < 0 || f > maxRaccoonDeepSeekMinMaxTokens || float64(int(f)) != f {
			return 0, false
		}
		return int(f), true
	}
}

func parseHistoryLimit(v any) (float64, bool) {
	var size float64
	switch value := v.(type) {
	case int:
		size = float64(value)
	case int64:
		size = float64(value)
	default:
		var ok bool
		size, ok = numberFloat(v)
		if !ok {
			return 0, false
		}
	}
	if !(size >= 0 && size <= maxHistoryLimitMiB) {
		return 0, false
	}
	return size, true
}

// HistoryLimits reads both channel limits from the same settings snapshot.
// The MiB keys are the original provider-specific keys, including on upgrade.
func (s *Store) HistoryLimits(channel string) (mib float64, tokens int, report bool) {
	g, _ := s.View()["upstream"].(map[string]any)
	mib, _ = parseHistoryLimit(g[channel+"_history_limit_mib"])
	tokens = intOf(g[channel+"_history_limit_tokens"])
	report, _ = g["history_report_removed_tokens"].(bool)
	return
}

func parseHistoryTokens(v any) (int, bool) {
	const maximum = 1<<31 - 1
	if text, ok := v.(string); ok {
		text = strings.ToLower(strings.TrimSpace(text))
		digits, kilo := strings.CutSuffix(text, "k")
		n, err := strconv.ParseUint(digits, 10, 31)
		if kilo {
			n *= 1000
		}
		return int(n), err == nil && n <= maximum
	}
	n, ok := numberFloat(v)
	if i, isInt := v.(int); isInt {
		n, ok = float64(i), true
	}
	return int(n), ok && n >= 0 && n <= maximum && n == float64(int(n))
}

func positiveInt(v any, def int) int {
	switch t := v.(type) {
	case bool:
		return def
	default:
		n := intOf(t)
		if n >= 1 {
			if _, isStr := v.(string); isStr {
				return def // the legacy loader only accepts real integers
			}
			return n
		}
	}
	return def
}

func trimmedString(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

// UpstreamConfig returns the upstream group with legacy defaults and validation.
func (s *Store) UpstreamConfig() UpstreamConfig {
	g, _ := s.View()["upstream"].(map[string]any)
	codeArtsHistoryLimit, _ := parseHistoryLimit(g[codeArtsHistoryLimitKey])
	raccoonHistoryLimit, _ := parseHistoryLimit(g[raccoonHistoryLimitKey])
	mistralHistoryLimit, _ := parseHistoryLimit(g[mistralHistoryLimitKey])
	raccoonMinMaxTokens := DefaultRaccoonDeepSeekMinMaxTokens
	if raw, ok := g[raccoonDeepSeekMinMaxTokensKey]; ok && raw != nil {
		if n, valid := parseRaccoonMinMaxTokens(raw); valid {
			raccoonMinMaxTokens = n
		}
	}
	raccoonDefaultLowEffort := DefaultRaccoonDeepSeekDefaultLowEffort
	if b, ok := g[raccoonDeepSeekDefaultLowEffortKey].(bool); ok {
		raccoonDefaultLowEffort = b
	}
	mistralH2Enabled, mistralH2Conns := envMistralH2Defaults()
	if b, ok := g[mistralH2EnabledKey].(bool); ok {
		mistralH2Enabled = b
	}
	if raw, ok := g[mistralH2ConnsKey]; ok && raw != nil {
		if n, valid := parseMistralH2Conns(raw); valid {
			mistralH2Conns = n
		}
	}
	return UpstreamConfig{
		HeaderTimeout:                   time.Duration(positiveInt(g["header_timeout_seconds"], DefaultHeaderTimeoutSeconds)) * time.Second,
		IdleTimeout:                     time.Duration(positiveInt(g["idle_timeout_seconds"], DefaultIdleTimeoutSeconds)) * time.Second,
		CodeArtsHistoryLimitMiB:         codeArtsHistoryLimit,
		RaccoonHistoryLimitMiB:          raccoonHistoryLimit,
		MistralHistoryLimitMiB:          mistralHistoryLimit,
		MistralH2Enabled:                mistralH2Enabled,
		MistralH2Conns:                  mistralH2Conns,
		RaccoonDeepSeekMinMaxTokens:     raccoonMinMaxTokens,
		RaccoonDeepSeekDefaultLowEffort: raccoonDefaultLowEffort,
		DeviceToken:                     trimmedString(g["device_token"]),
		DeviceTokenFile:                 trimmedString(g["device_token_file"]),
	}
}

// PromptRule is one inline system-prompt rule. A rule may scope itself to a
// channel, to a (channel, model) pair, and/or to one API key.
type PromptRule struct {
	ID    string `json:"id"`
	Name  string `json:"name,omitempty"`
	Realm string `json:"realm"`           // channel id, or "" / "*" for global
	Model string `json:"model,omitempty"` // empty = all models; supports glob patterns
	// Key is an API key id (not the secret). Empty means every key, which is
	// the default the panel offers. A non-empty value makes the rule apply only
	// when the request authenticated with that key, so one gateway can carry a
	// different prompt per tenant.
	Key     string `json:"key,omitempty"`
	Mode    string `json:"mode"` // append | custom
	Content string `json:"content"`
	// Preset references a built-in body from prompt_presets.go by id. When it
	// resolves, the preset body wins over Content unless the operator edited
	// the body by hand (Content then differs from the preset and Content wins).
	// Empty means the rule carries its own body.
	Preset  string `json:"preset,omitempty"`
	Enabled bool   `json:"enabled"`

	// Fine-grained Agent cleanup controls (only applied when Mode == "custom").
	// Nil booleans default to true so existing custom rules safely strip Agent
	// boilerplate while preserving user-authored AGENTS.md / CLAUDE.md files.
	StripAgentUser  *bool `json:"strip_agent_user,omitempty"`
	KeepProjectDocs *bool `json:"keep_project_docs,omitempty"`
	// ToolsMode controls how tools[] definitions are handled in custom mode:
	// "keep" (default), "compact" (shorten bloated Agent descriptions), or
	// "strip" (drop tools/tool_choice completely).
	ToolsMode string `json:"tools_mode,omitempty"`
	// RefusalRetry enables automatic refusal re-sampling on this rule, scoped
	// together with this rule's Key + Realm + Model. Works for both append and
	// custom modes.
	RefusalRetry         bool `json:"refusal_retry,omitempty"`
	RefusalRetryAttempts int  `json:"refusal_retry_attempts,omitempty"`
}

// EffectiveRefusalRetryAttempts returns the clamped attempt count for this
// rule (1..10, defaulting to DefaultAnswerRetryAttempts when 0).
func (r PromptRule) EffectiveRefusalRetryAttempts() int {
	if r.RefusalRetryAttempts <= 0 {
		return DefaultAnswerRetryAttempts
	}
	return clampAttempts(r.RefusalRetryAttempts)
}

// EffectiveStripAgentUser reports whether custom mode should clean
// Agent-injected blocks from role="user" messages (defaults to true).
func (r PromptRule) EffectiveStripAgentUser() bool {
	if r.StripAgentUser == nil {
		return true
	}
	return *r.StripAgentUser
}

// EffectiveKeepProjectDocs reports whether user-authored AGENTS.md / CLAUDE.md
// blocks should be preserved when stripping Agent user blocks (defaults to true).
func (r PromptRule) EffectiveKeepProjectDocs() bool {
	if r.KeepProjectDocs == nil {
		return true
	}
	return *r.KeepProjectDocs
}

// EffectiveToolsMode returns the normalized tools handling mode for custom
// rules: "keep" (default), "compact", or "strip".
func (r PromptRule) EffectiveToolsMode() string {
	switch strings.ToLower(strings.TrimSpace(r.ToolsMode)) {
	case "compact":
		return "compact"
	case "strip":
		return "strip"
	default:
		return "keep"
	}
}

// effectiveContent is the body a rule actually contributes. A resolved preset
// makes the rule self-updating across releases; a hand-edited body keeps the
// operator's wording.
func (r PromptRule) effectiveContent() string {
	inline := strings.TrimSpace(r.Content)
	preset, ok := LookupPromptPreset(r.Preset)
	if !ok {
		return inline
	}
	if inline == "" || inline == strings.TrimSpace(preset.Content) {
		return strings.TrimSpace(preset.Content)
	}
	return inline
}

// PromptConfig is the gateway system-prompt configuration.
type PromptConfig struct {
	Mode    string // legacy global mode: passthrough | custom | append
	File    string // legacy prompt file path
	Content string // inline global prompt content (preferred over File when non-empty)
	// Sanitize is the WorkBuddy default structured rewrite strength:
	// off | identity | full. Empty reads as identity.
	Sanitize string
	// SanitizeByRealm holds per-channel sanitize overrides (realm -> off | identity | full).
	SanitizeByRealm map[string]string
	// Rules holds inline channel / channel+model prompt rules.
	Rules []PromptRule
}

// PromptConfig returns the prompt group (O(1) lock-free cached lookup).
func (s *Store) PromptConfig() PromptConfig {
	if s == nil {
		return PromptConfig{Mode: "passthrough", Sanitize: "identity"}
	}
	return s.refresh().promptCfg
}

func parsePromptConfig(d Doc) PromptConfig {
	g, _ := d["prompt"].(map[string]any)
	mode := "passthrough"
	if m, ok := g["mode"].(string); ok {
		switch lm := strings.ToLower(strings.TrimSpace(m)); lm {
		case "passthrough", "custom", "append":
			mode = lm
		}
	}
	sanitize := "identity"
	if v, ok := g["sanitize"].(string); ok {
		switch lv := strings.ToLower(strings.TrimSpace(v)); lv {
		case "off", "identity", "full":
			sanitize = lv
		}
	}
	byRealm := map[string]string{}
	if rawMap, ok := g["sanitize_by_realm"].(map[string]any); ok {
		for k, v := range rawMap {
			rn := strings.ToLower(strings.TrimSpace(k))
			sv, _ := v.(string)
			sv = strings.ToLower(strings.TrimSpace(sv))
			if rn != "" && (sv == "off" || sv == "identity" || sv == "full") {
				byRealm[rn] = sv
			}
		}
	}
	var rules []PromptRule
	if rawRules, ok := g["rules"]; ok && rawRules != nil {
		if b, err := json.Marshal(rawRules); err == nil {
			var parsed []PromptRule
			if json.Unmarshal(b, &parsed) == nil {
				for i, r := range parsed {
					r = normalizePromptRule(r, i+1)
					if r.Mode != "" {
						rules = append(rules, r)
					}
				}
			}
		}
	}
	content, _ := g["content"].(string)
	return PromptConfig{
		Mode:            mode,
		File:            trimmedString(g["file"]),
		Content:         content,
		Sanitize:        sanitize,
		SanitizeByRealm: byRealm,
		Rules:           rules,
	}
}

func normalizePromptRule(r PromptRule, idx int) PromptRule {
	r.ID = strings.TrimSpace(r.ID)
	if r.ID == "" {
		r.ID = "rule-" + randHex(4)
		_ = idx
	}
	r.Name = strings.TrimSpace(r.Name)
	r.Realm = strings.ToLower(strings.TrimSpace(r.Realm))
	if r.Realm == "all" {
		r.Realm = "*"
	}
	r.Model = strings.TrimSpace(r.Model)
	// Empty means "every key". "*" is accepted as a readable synonym so a hand
	// edited file can say what the panel shows.
	r.Key = strings.TrimSpace(r.Key)
	if r.Key == "*" {
		r.Key = ""
	}
	// A preset id that does not resolve is cleared rather than kept: leaving a
	// dangling id would make the rule silently contribute nothing once its
	// inline body was emptied.
	r.Preset = strings.ToLower(strings.TrimSpace(r.Preset))
	if _, ok := LookupPromptPreset(r.Preset); !ok {
		r.Preset = ""
	}
	switch strings.ToLower(strings.TrimSpace(r.Mode)) {
	case "custom", "append":
		r.Mode = strings.ToLower(strings.TrimSpace(r.Mode))
	default:
		r.Mode = ""
	}
	switch strings.ToLower(strings.TrimSpace(r.ToolsMode)) {
	case "compact", "strip", "keep":
		r.ToolsMode = strings.ToLower(strings.TrimSpace(r.ToolsMode))
	default:
		r.ToolsMode = ""
	}
	if r.RefusalRetryAttempts > 0 {
		r.RefusalRetryAttempts = clampAttempts(r.RefusalRetryAttempts)
	} else {
		r.RefusalRetryAttempts = 0
	}
	return r
}

// SanitizeFor returns the effective system-prompt sanitization level for one
// channel. Only WorkBuddy (intl/cn) defaults to enabled (inheriting the global
// sanitize setting, default "identity"); all other channels default to "off"
// unless explicitly configured in SanitizeByRealm.
func (c PromptConfig) SanitizeFor(realmName string) string {
	rn := strings.ToLower(strings.TrimSpace(realmName))
	if v, ok := c.SanitizeByRealm[rn]; ok && v != "" {
		return v
	}
	if realm.Family(rn) == "workbuddy" {
		if c.Sanitize != "" {
			return c.Sanitize
		}
		return "identity"
	}
	return "off"
}

func matchPromptModel(pattern, model string) bool {
	p := strings.ToLower(strings.TrimSpace(pattern))
	m := strings.ToLower(strings.TrimSpace(model))
	if p == "" || p == "*" {
		return true
	}
	if p == m {
		return true
	}
	ok, err := path.Match(p, m)
	return err == nil && ok
}

// PromptResolution is the effective system-prompt decision for one
// (channel, model) pair.
type PromptResolution struct {
	Mode string // passthrough | append | custom
	Text string
	// FromRule reports that an inline rule produced Text, as opposed to the
	// legacy global fallback.
	FromRule bool
	// Replaced reports that Text replaces the client's system prompt wholesale
	// (custom mode). Callers must stop sanitizing in that case: the sanitizer
	// runs after the prompt is installed and would rewrite the injected body
	// back to its own neutral prompt.
	Replaced bool
	// Fine-grained Agent cleanup flags for custom mode.
	StripAgentUser  bool
	KeepProjectDocs bool
	ToolsMode       string // keep | compact | strip
}

// Resolve resolves the effective prompt for a given (realm, model).
// Inline rules are checked first (most specific custom rule wins; matching
// append rules are concatenated in order). A rule that references a built-in
// preset contributes the preset body, so release-updated wording reaches the
// upstream without the operator re-editing settings.json.
// If no inline rule matches, WorkBuddy channels fall back to legacy global
// Mode/Content/File while non-WorkBuddy channels remain passthrough.
// Resolve keeps the key-agnostic signature: it resolves as if the request
// carried no API key, which matches every rule that does not scope itself.
func (c PromptConfig) Resolve(realmName, model string, fallbackFile func(PromptConfig) string) PromptResolution {
	return c.ResolveForKey(realmName, model, "", fallbackFile)
}

// ResolveForKey resolves the effective prompt for a (realm, model, api key).
// A rule with a non-empty Key participates only when keyID matches, so a key
// bound rule never leaks into another tenant's request. Key scoping ranks above
// channel and model: a rule naming a key is the most specific thing an operator
// can write.
func (c PromptConfig) ResolveForKey(realmName, model, keyID string, fallbackFile func(PromptConfig) string) PromptResolution {
	rn := strings.ToLower(strings.TrimSpace(realmName))
	key := strings.TrimSpace(keyID)
	type matched struct {
		rule PromptRule
		body string
		// rank bits: 4 = key scoped, 2 = channel scoped, 1 = model scoped.
		// 0 = global, 7 = key+channel+model.
		rank int
		idx  int
	}
	var hits []matched
	for i, r := range c.Rules {
		body := r.effectiveContent()
		if !r.Enabled || body == "" {
			continue
		}
		ruleKey := strings.TrimSpace(r.Key)
		if ruleKey != "" && (key == "" || ruleKey != key) {
			continue
		}
		isGlobal := r.Realm == "" || r.Realm == "*"
		if !isGlobal && r.Realm != rn {
			continue
		}
		hasModel := strings.TrimSpace(r.Model) != "" && strings.TrimSpace(r.Model) != "*"
		if hasModel && !matchPromptModel(r.Model, model) {
			continue
		}
		rank := 0
		if ruleKey != "" {
			rank += 4
		}
		if !isGlobal {
			rank += 2
		}
		if hasModel {
			rank++
		}
		hits = append(hits, matched{rule: r, body: body, rank: rank, idx: i})
	}
	if len(hits) > 0 {
		// Find highest-specificity custom rule, if any.
		bestCustom := -1
		for i, h := range hits {
			if h.rule.Mode == "custom" {
				if bestCustom < 0 || h.rank >= hits[bestCustom].rank {
					bestCustom = i
				}
			}
		}
		if bestCustom >= 0 {
			baseRank := hits[bestCustom].rank
			parts := []string{hits[bestCustom].body}
			for _, h := range hits {
				if h.rule.Mode == "append" && h.rank >= baseRank {
					parts = append(parts, h.body)
				}
			}
			win := hits[bestCustom].rule
			return PromptResolution{
				Mode:            "custom",
				Text:            strings.Join(parts, "\n\n"),
				FromRule:        true,
				Replaced:        true,
				StripAgentUser:  win.EffectiveStripAgentUser(),
				KeepProjectDocs: win.EffectiveKeepProjectDocs(),
				ToolsMode:       win.EffectiveToolsMode(),
			}
		}
		// Only append rules matched: combine from broader to more specific.
		parts := make([]string, 0, len(hits))
		for targetRank := 0; targetRank <= 7; targetRank++ {
			for _, h := range hits {
				if h.rank == targetRank && h.rule.Mode == "append" {
					parts = append(parts, h.body)
				}
			}
		}
		if len(parts) > 0 {
			return PromptResolution{Mode: "append", Text: strings.Join(parts, "\n\n"), FromRule: true}
		}
	}
	// Legacy global prompt fallback applies to WorkBuddy (and global inline content when set).
	if realm.Family(rn) == "workbuddy" {
		if c.Mode == "custom" || c.Mode == "append" {
			isCustom := c.Mode == "custom"
			if strings.TrimSpace(c.Content) != "" {
				return PromptResolution{
					Mode: c.Mode, Text: c.Content, Replaced: isCustom,
					StripAgentUser: isCustom, KeepProjectDocs: true, ToolsMode: "keep",
				}
			}
			if fallbackFile != nil {
				return PromptResolution{
					Mode: c.Mode, Text: fallbackFile(c), Replaced: isCustom,
					StripAgentUser: isCustom, KeepProjectDocs: true, ToolsMode: "keep",
				}
			}
		}
		return PromptResolution{Mode: c.Mode}
	}
	return PromptResolution{Mode: "passthrough"}
}

// ResolvePromptFor keeps the original (mode, text) shape for existing callers.
func (c PromptConfig) ResolvePromptFor(realmName, model string, fallbackFile func(PromptConfig) string) (string, string) {
	res := c.ResolveForKey(realmName, model, "", fallbackFile)
	return res.Mode, res.Text
}

// HasAnyRefusalRetry reports whether at least one enabled prompt rule has
// refusal retry turned on.
func (c PromptConfig) HasAnyRefusalRetry() bool {
	for _, r := range c.Rules {
		if r.Enabled && r.RefusalRetry {
			return true
		}
	}
	return false
}

// MayMatchRefusalRetry reports whether any enabled prompt rule with refusal
// retry could match (realmName, keyID) for some model. Used as a fast
// pre-check before buffering a request body.
func (c PromptConfig) MayMatchRefusalRetry(realmName, keyID string) bool {
	rn := strings.ToLower(strings.TrimSpace(realmName))
	key := strings.TrimSpace(keyID)
	for _, r := range c.Rules {
		if !r.Enabled || !r.RefusalRetry {
			continue
		}
		ruleKey := strings.TrimSpace(r.Key)
		if ruleKey != "" && (key == "" || ruleKey != key) {
			continue
		}
		isGlobal := r.Realm == "" || r.Realm == "*"
		if !isGlobal && r.Realm != rn {
			continue
		}
		return true
	}
	return false
}

// ResolveRefusalRetry checks whether any matching enabled prompt rule enables
// refusal retry for (realmName, model, keyID), ranking specificity identically
// to ResolveForKey (Key > Channel > Model; later rules break ties).
func (c PromptConfig) ResolveRefusalRetry(realmName, model, keyID string) (enabled bool, attempts int) {
	rn := strings.ToLower(strings.TrimSpace(realmName))
	key := strings.TrimSpace(keyID)
	bestRank := -1
	for _, r := range c.Rules {
		if !r.Enabled || !r.RefusalRetry {
			continue
		}
		ruleKey := strings.TrimSpace(r.Key)
		if ruleKey != "" && (key == "" || ruleKey != key) {
			continue
		}
		isGlobal := r.Realm == "" || r.Realm == "*"
		if !isGlobal && r.Realm != rn {
			continue
		}
		hasModel := strings.TrimSpace(r.Model) != "" && strings.TrimSpace(r.Model) != "*"
		if hasModel && !matchPromptModel(r.Model, model) {
			continue
		}
		rank := 0
		if ruleKey != "" {
			rank += 4
		}
		if !isGlobal {
			rank += 2
		}
		if hasModel {
			rank++
		}
		if rank >= bestRank {
			bestRank = rank
			enabled = true
			attempts = r.EffectiveRefusalRetryAttempts()
		}
	}
	return enabled, attempts
}

type deviceTokenCache struct {
	mu    sync.Mutex
	key   string
	token string
	at    time.Time
}

const (
	deviceTokenTTL      = 5 * time.Minute
	deviceTokenMaxBytes = 1024
)

// ResolveDeviceToken returns the optional X-Device-Token: a literal value or the
// content of a token file (at most 1 KiB, trimmed), cached for five minutes.
// Any failure degrades to an empty token.
func (s *Store) ResolveDeviceToken() string {
	cfg := s.UpstreamConfig()
	key := cfg.DeviceToken
	if key == "" {
		key = cfg.DeviceTokenFile
	}
	if key == "" {
		return ""
	}
	c := &s.dev
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.key == key && time.Since(c.at) < deviceTokenTTL {
		return c.token
	}
	token := cfg.DeviceToken
	if token == "" && cfg.DeviceTokenFile != "" {
		if st, err := os.Stat(cfg.DeviceTokenFile); err == nil && st.Size() <= deviceTokenMaxBytes {
			if b, err := os.ReadFile(cfg.DeviceTokenFile); err == nil {
				token = strings.TrimSpace(string(b))
			}
		}
	}
	c.key, c.token, c.at = key, token, time.Now()
	return token
}
