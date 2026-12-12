package settings

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"wb2api/internal/realm"
)

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newKeySecret() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return "wb-" + base64.RawURLEncoding.EncodeToString(b)
}

func stamp() string { return time.Now().Format("2006/01/02 15:04") }

// ----------------------------------------------------------------- API keys

// KeyInput describes a key to create or change. A nil field keeps the stored
// value (so a partial client never silently clears an exit binding or a model
// restriction).
type KeyInput struct {
	Name     *string
	Key      *string // a new secret; nil on create generates one
	Realm    *string
	Models   *[]string
	Accounts *[]string
	// MistralScope pins the key to one mistral budget ("vibe" | "studio"); an
	// empty string clears the pin. Ignored for other realms.
	MistralScope     *string
	ConcurrencyLimit *int
	TPSLimit         *float64
	Enabled          *bool
	Debug            *bool
}

func (in KeyInput) validate() error {
	if in.Key != nil && strings.TrimSpace(*in.Key) != "" && len(strings.TrimSpace(*in.Key)) < 4 {
		return errors.New("api key must be at least 4 characters")
	}
	if in.Realm != nil {
		r := strings.ToLower(strings.TrimSpace(*in.Realm))
		if r != "" && !realm.Valid(r) {
			return errors.New("realm must be a valid built-in or custom channel, or empty")
		}
	}
	if in.ConcurrencyLimit != nil && *in.ConcurrencyLimit < 0 {
		return errors.New("concurrency_limit cannot be negative")
	}
	if in.TPSLimit != nil && (*in.TPSLimit < -1 || *in.TPSLimit > 1000) {
		return errors.New("tps_limit must be -1 (off), 0 (follow global) or between 0.1 and 1000")
	}
	if in.TPSLimit != nil && *in.TPSLimit > 0 && *in.TPSLimit < 0.1 {
		return errors.New("tps_limit must be at least 0.1 when enabled")
	}
	if in.MistralScope != nil {
		if v := strings.ToLower(strings.TrimSpace(*in.MistralScope)); v != "" && v != "vibe" && v != "studio" {
			return errors.New("mistral_scope must be vibe, studio or empty")
		}
	}
	return nil
}

func rawKeys(d Doc) []any {
	l, _ := d["api_keys"].([]any)
	return l
}

func findKey(list []any, id string) (map[string]any, int) {
	for i, raw := range list {
		if m, ok := raw.(map[string]any); ok && fmt.Sprint(m["id"]) == id {
			return m, i
		}
	}
	return nil, -1
}

func applyKeyInput(m map[string]any, in KeyInput) {
	secret := storedKeySecret(m)
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if name == "" {
			name = "未命名"
		}
		m["name"] = name
	}
	if in.Key != nil && strings.TrimSpace(*in.Key) != "" {
		secret = strings.TrimSpace(*in.Key)
	}
	if in.Realm != nil {
		m["realm"] = strings.ToLower(strings.TrimSpace(*in.Realm))
	}
	if in.Models != nil {
		m["models"] = cleanModelPatterns(stringsToAny(*in.Models))
	}
	if in.Accounts != nil {
		m["accounts"] = cleanAccountPatterns(stringsToAny(*in.Accounts))
	}
	if in.MistralScope != nil {
		// An unknown value is refused by validate(); here the empty string is
		// the documented way to clear the pin, and recomputation re-derives it
		// as "no pin".
		if scope := mistralScopeOfKey(map[string]any{mistralScopeField: *in.MistralScope}); scope != "" {
			m[mistralScopeField] = scope
		} else {
			delete(m, mistralScopeField)
		}
	}
	if in.ConcurrencyLimit != nil {
		m["concurrency_limit"] = *in.ConcurrencyLimit
	}
	if in.TPSLimit != nil {
		m["tps_limit"] = *in.TPSLimit
	}
	if in.Enabled != nil {
		m["enabled"] = *in.Enabled
	}
	if in.Debug != nil {
		m["debug"] = *in.Debug
	}
	setStoredKeySecret(m, secret)
}

func stringsToAny(l []string) []any {
	out := make([]any, len(l))
	for i, s := range l {
		out[i] = s
	}
	return out
}

// CreateKey adds an API key (generating the secret when none is given) and
// returns the stored entry, secret included — the one time it is shown.
func (s *Store) CreateKey(in KeyInput) (APIKey, error) {
	if err := in.validate(); err != nil {
		return APIKey{}, err
	}
	var id string
	err := s.Update(func(d Doc) error {
		if in.Key == nil || strings.TrimSpace(*in.Key) == "" {
			k := newKeySecret()
			in.Key = &k
		}
		list := rawKeys(d)
		for _, raw := range list {
			if m, ok := raw.(map[string]any); ok && storedKeySecret(m) == strings.TrimSpace(*in.Key) && strings.TrimSpace(truthyStr(m["deleted_at"])) == "" {
				return errors.New("that key already exists")
			}
		}
		id = randHex(6)
		m := map[string]any{"id": id, "name": "未命名", "key": "", "realm": "", "models": []any{}, "accounts": []any{},
			"concurrency_limit": 0, "enabled": true, "debug": false, "created_at": stamp(), "deleted_at": ""}
		applyKeyInput(m, in)
		d["api_keys"] = append(list, m)
		delete(d, "api_key")
		delete(d, "api_key_set")
		return nil
	})
	if err != nil {
		return APIKey{}, err
	}
	for _, k := range s.APIKeys(true) {
		if k.ID == id {
			return k, nil
		}
	}
	return APIKey{}, errors.New("key vanished after saving")
}

// UpdateKey changes an existing live key.
func (s *Store) UpdateKey(id string, in KeyInput) error {
	if err := in.validate(); err != nil {
		return err
	}
	return s.Update(func(d Doc) error {
		m, _ := findKey(rawKeys(d), id)
		if m == nil {
			return fmt.Errorf("unknown key %q", id)
		}
		if strings.TrimSpace(truthyStr(m["deleted_at"])) != "" {
			return errors.New("a deleted key cannot be changed")
		}
		if in.Key != nil && strings.TrimSpace(*in.Key) != "" {
			for _, raw := range rawKeys(d) {
				if other, ok := raw.(map[string]any); ok && fmt.Sprint(other["id"]) != id &&
					storedKeySecret(other) == strings.TrimSpace(*in.Key) && strings.TrimSpace(truthyStr(other["deleted_at"])) == "" {
					return errors.New("that key already exists")
				}
			}
		}
		applyKeyInput(m, in)
		return nil
	})
}

// DeleteKey retires a key: the row stays (the usage log attributes spend by id)
// but its secret is wiped, so it can never authenticate again.
func (s *Store) DeleteKey(id string) error {
	return s.Update(func(d Doc) error {
		m, _ := findKey(rawKeys(d), id)
		if m == nil {
			return fmt.Errorf("unknown key %q", id)
		}
		setStoredKeySecret(m, "")
		m["enabled"] = false
		m["deleted_at"] = stamp()
		return nil
	})
}

// RevealKey returns a live key's secret.
func (s *Store) RevealKey(id string) (string, bool) {
	for _, k := range s.APIKeys(false) {
		if k.ID == id && k.Key != "" {
			return k.Key, true
		}
	}
	return "", false
}

// ----------------------------------------------------------- proxy slots

// ProxySlot is a named outbound proxy.
type ProxySlot struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Enabled     bool   `json:"enabled"`
	IP          string `json:"ip"`
	Country     string `json:"country"`
	CountryCode string `json:"country_code"`
	IPType      string `json:"ip_type"`
	ISP         string `json:"isp"`
	ASN         string `json:"asn"`
	ProbedAt    int64  `json:"probed_at"`
}

func slotFromRaw(raw any) (ProxySlot, bool) {
	m, ok := raw.(map[string]any)
	if !ok {
		return ProxySlot{}, false
	}
	u := strings.TrimSpace(trimmedString(m["url"]))
	if u == "" {
		return ProxySlot{}, false
	}
	en := true
	if b, ok := m["enabled"].(bool); ok && !b {
		en = false
	}
	return ProxySlot{
		ID: trimmedString(m["id"]), Name: trimmedString(m["name"]), URL: u, Enabled: en,
		IP: trimmedString(m["ip"]), Country: trimmedString(m["country"]),
		CountryCode: strings.ToUpper(trimmedString(m["country_code"])), IPType: strings.ToLower(trimmedString(m["ip_type"])),
		ISP: trimmedString(m["isp"]), ASN: trimmedString(m["asn"]), ProbedAt: int64(intOf(m["probed_at"])),
	}, true
}

// ProxySlots lists the configured slots in stored order.
func (s *Store) ProxySlots() []ProxySlot {
	list, _ := s.View()["proxy_slots"].([]any)
	var out []ProxySlot
	seen := map[string]bool{}
	for _, raw := range list {
		sl, ok := slotFromRaw(raw)
		if !ok || seen[sl.URL] {
			continue
		}
		seen[sl.URL] = true
		if sl.ID == "" {
			sl.ID = fmt.Sprintf("slot-%d", len(out)+1)
		}
		out = append(out, sl)
	}
	return out
}

func validProxyURL(u string) error {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" {
		return errors.New("proxy must be a URL like http://host:port or socks5://host:port")
	}
	switch p.Scheme {
	case "http", "https", "socks5", "socks5h":
		return nil
	}
	return errors.New("proxy scheme must be http, https, socks5 or socks5h")
}

// SetProxySlots replaces the slot list. Ids come from a counter that only ever
// grows: accounts persist the id they are bound to, so recycling a freed id
// would silently re-point an account at a different exit.
func (s *Store) SetProxySlots(slots []ProxySlot) ([]ProxySlot, error) {
	for _, sl := range slots {
		if err := validProxyURL(strings.TrimSpace(sl.URL)); err != nil {
			return nil, err
		}
	}
	var out []ProxySlot
	err := s.Update(func(d Doc) error {
		seq := intOf(d["proxy_slot_seq"])
		old, _ := d["proxy_slots"].([]any)
		if len(old) > seq {
			seq = len(old)
		}
		bump := func(id string) {
			var n int
			if _, err := fmt.Sscanf(id, "slot-%d", &n); err == nil && n > seq {
				seq = n
			}
		}
		for _, raw := range old {
			if m, ok := raw.(map[string]any); ok {
				bump(trimmedString(m["id"]))
			}
		}
		for _, sl := range slots {
			bump(sl.ID)
		}
		seen := map[string]bool{}
		ids := map[string]bool{}
		var stored []any
		for _, sl := range slots {
			sl.URL = strings.TrimSpace(sl.URL)
			if sl.URL == "" || seen[sl.URL] {
				continue
			}
			seen[sl.URL] = true
			if sl.ID == "" || ids[sl.ID] {
				seq++
				sl.ID = fmt.Sprintf("slot-%d", seq)
			}
			ids[sl.ID] = true
			sl.CountryCode = strings.ToUpper(sl.CountryCode)
			sl.IPType = strings.ToLower(sl.IPType)
			out = append(out, sl)
			stored = append(stored, map[string]any{"id": sl.ID, "name": strings.TrimSpace(sl.Name), "url": sl.URL,
				"enabled": sl.Enabled, "ip": sl.IP, "country": sl.Country, "country_code": sl.CountryCode,
				"ip_type": sl.IPType, "isp": sl.ISP, "asn": sl.ASN, "probed_at": sl.ProbedAt})
		}
		d["proxy_slots"] = stored
		d["proxy_slot_seq"] = seq
		return nil
	})
	return out, err
}

// ------------------------------------------------------- simple groups

// SetUpstream validates and stores the upstream settings group.
func (s *Store) SetUpstream(patch map[string]any) (UpstreamConfig, error) {
	clean := map[string]any{}
	for k, v := range patch {
		switch k {
		case "header_timeout_seconds", "idle_timeout_seconds":
			n := intOf(v)
			if n < 1 {
				return UpstreamConfig{}, fmt.Errorf("%s must be a whole number of seconds, at least 1", k)
			}
			if n > 24*3600 {
				return UpstreamConfig{}, fmt.Errorf("%s cannot be more than a day", k)
			}
			clean[k] = n
		case mistralH2EnabledKey, "history_report_removed_tokens":
			b, ok := v.(bool)
			if !ok {
				return UpstreamConfig{}, fmt.Errorf("%s must be a boolean", k)
			}
			clean[k] = b
		case mistralH2ConnsKey:
			n, ok := parseMistralH2Conns(v)
			if !ok {
				return UpstreamConfig{}, fmt.Errorf("%s must be a whole number between 1 and %d", k, maxMistralH2Conns)
			}
			clean[k] = n
		case raccoonDeepSeekMinMaxTokensKey:
			n, ok := parseRaccoonMinMaxTokens(v)
			if !ok {
				return UpstreamConfig{}, fmt.Errorf("%s must be a whole number between 0 and %d", k, maxRaccoonDeepSeekMinMaxTokens)
			}
			clean[k] = n
		case raccoonDeepSeekDefaultLowEffortKey:
			b, ok := v.(bool)
			if !ok {
				return UpstreamConfig{}, fmt.Errorf("%s must be a boolean", k)
			}
			clean[k] = b
		case "device_token", "device_token_file":
			str, ok := v.(string)
			if !ok {
				return UpstreamConfig{}, fmt.Errorf("%s must be a string", k)
			}
			clean[k] = strings.TrimSpace(str)
		default:
			channel, mib := strings.CutSuffix(k, "_history_limit_mib")
			if !mib {
				var tokens bool
				channel, tokens = strings.CutSuffix(k, "_history_limit_tokens")
				if !tokens {
					return UpstreamConfig{}, fmt.Errorf("unknown upstream setting %q", k)
				}
			}
			if !realm.IsBuiltIn(channel) {
				if _, ok := s.CustomChannel(channel); !ok {
					return UpstreamConfig{}, fmt.Errorf("unknown channel %q", channel)
				}
			}
			if mib {
				n, ok := parseHistoryLimit(v)
				if !ok {
					return UpstreamConfig{}, fmt.Errorf("%s must be a number between 0 and %d", k, maxHistoryLimitMiB)
				}
				clean[k] = n
			} else {
				n, ok := parseHistoryTokens(v)
				if !ok {
					return UpstreamConfig{}, fmt.Errorf("%s must be a non-negative token count, e.g. 128k", k)
				}
				clean[k] = n
			}
		}
	}
	err := s.Update(func(d Doc) error {
		cur, _ := d["upstream"].(map[string]any)
		d["upstream"] = DeepMerge(cur, clean)
		return nil
	})
	return s.UpstreamConfig(), err
}

// SetPrompt validates and stores the prompt mode.
func (s *Store) SetPrompt(patch map[string]any) (PromptConfig, error) {
	clean := map[string]any{}
	for k, v := range patch {
		str, ok := v.(string)
		switch k {
		case "mode":
			if !ok {
				return s.PromptConfig(), errors.New("prompt mode must be a string")
			}
			mode := strings.ToLower(strings.TrimSpace(str))
			if mode != "passthrough" && mode != "custom" && mode != "append" {
				return s.PromptConfig(), errors.New("prompt mode must be passthrough, custom or append")
			}
			clean[k] = mode
		case "file":
			if !ok {
				return s.PromptConfig(), errors.New("prompt file must be a string")
			}
			clean[k] = strings.TrimSpace(str)
		case "content":
			if !ok {
				return s.PromptConfig(), errors.New("prompt content must be a string")
			}
			clean[k] = str
		case "sanitize":
			if !ok {
				return s.PromptConfig(), errors.New("prompt sanitize must be a string")
			}
			mode := strings.ToLower(strings.TrimSpace(str))
			if mode != "off" && mode != "identity" && mode != "full" {
				return s.PromptConfig(), errors.New("prompt sanitize must be off, identity or full")
			}
			clean[k] = mode
		case "sanitize_by_realm":
			rawMap, okMap := v.(map[string]any)
			if !okMap {
				return s.PromptConfig(), errors.New("sanitize_by_realm must be an object")
			}
			norm := map[string]any{}
			for rk, rv := range rawMap {
				rn := strings.ToLower(strings.TrimSpace(rk))
				if !realm.Valid(rn) {
					return s.PromptConfig(), fmt.Errorf("unknown channel %q in sanitize_by_realm", rk)
				}
				sv, _ := rv.(string)
				sv = strings.ToLower(strings.TrimSpace(sv))
				if sv == "" || sv == "default" {
					continue // omitted = inherit default
				}
				if sv != "off" && sv != "identity" && sv != "full" {
					return s.PromptConfig(), fmt.Errorf("invalid sanitize mode %q for %s", sv, rn)
				}
				norm[rn] = sv
			}
			clean[k] = norm
		case "rules":
			b, err := json.Marshal(v)
			if err != nil {
				return s.PromptConfig(), errors.New("invalid prompt rules")
			}
			var parsed []PromptRule
			if err := json.Unmarshal(b, &parsed); err != nil {
				return s.PromptConfig(), errors.New("prompt rules must be an array")
			}
			out := make([]any, 0, len(parsed))
			for i, r := range parsed {
				r = normalizePromptRule(r, i+1)
				if r.Realm != "" && r.Realm != "*" && !realm.Valid(r.Realm) {
					return s.PromptConfig(), fmt.Errorf("unknown channel %q in prompt rule", r.Realm)
				}
				if r.Mode != "append" && r.Mode != "custom" {
					return s.PromptConfig(), fmt.Errorf("prompt rule mode must be append or custom")
				}
				ruleDoc := map[string]any{
					"id":    r.ID,
					"name":  r.Name,
					"realm": r.Realm,
					"model": r.Model,
					"mode":  r.Mode,
					// key scoping must survive the write, otherwise the rule
					// silently widens to every tenant on the next restart.
					"key": r.Key,
					// preset must survive the write: the body lives in the gateway,
					// so a dropped id silently turns the rule into an empty one.
					"preset":  r.Preset,
					"content": r.Content,
					"enabled": r.Enabled,
				}
				if r.StripAgentUser != nil {
					ruleDoc["strip_agent_user"] = *r.StripAgentUser
				}
				if r.KeepProjectDocs != nil {
					ruleDoc["keep_project_docs"] = *r.KeepProjectDocs
				}
				if r.ToolsMode != "" {
					ruleDoc["tools_mode"] = r.ToolsMode
				}
				if r.RefusalRetry {
					ruleDoc["refusal_retry"] = true
				}
				if r.RefusalRetryAttempts > 0 {
					ruleDoc["refusal_retry_attempts"] = r.RefusalRetryAttempts
				}
				out = append(out, ruleDoc)
			}
			clean[k] = out
		default:
			return s.PromptConfig(), fmt.Errorf("unknown prompt setting %q", k)
		}
	}
	err := s.Update(func(d Doc) error {
		cur, _ := d["prompt"].(map[string]any)
		merged := DeepMerge(cur, clean)
		// Replace whole maps/slices so deleted entries do not linger.
		if _, has := clean["sanitize_by_realm"]; has {
			merged["sanitize_by_realm"] = clean["sanitize_by_realm"]
		}
		if _, has := clean["rules"]; has {
			merged["rules"] = clean["rules"]
		}
		d["prompt"] = merged
		return nil
	})
	return s.PromptConfig(), err
}

// Switches are the boolean toggles of the settings page.
var switchKeys = map[string]bool{
	"auto_switch_product": true, "egress_backoff_enabled": true, "free_model_credit_fallback": true,
	"enable_anthropic_messages": true, "auth_disabled": true, "remaining_priority_enabled": true,
	"local_web_tools": true, "log_db_enabled": true, "update_check_enabled": true,
	"daily_chat_web": true, "daily_chat_web_retry": true, "filter_models_by_key": true,
	"models_only_available": true,
	// mistral_auto_switch_channel: when one Mistral allowance (the $300 Vibe
	// budget) is spent, keep serving from the other (the $30 direct budget)
	// before the channel is cooled. Default ON -- see pool.MistralAutoSwitch.
	"mistral_auto_switch_channel": true,
	"vibe_studio_fallback":        true,
}

func (s *Store) VibeStudioFallback() bool {
	on, set := s.View()["vibe_studio_fallback"].(bool)
	return !set || on
}

// MistralAutoSwitch reports whether a spent Mistral budget falls through to the
// other one instead of cooling the channel. An unset key reads as true: a
// freshly upgraded install must not suddenly park every Mistral key.
func (s *Store) MistralAutoSwitch() bool {
	if v, ok := s.View()["mistral_auto_switch_channel"].(bool); ok {
		return v
	}
	return true
}

// SetDailyChatWebAttempts stores the total web-turn attempts (1..5).
func (s *Store) SetDailyChatWebAttempts(n int) error {
	if n < 1 || n > 5 {
		return fmt.Errorf("attempts must be between 1 and 5")
	}
	return s.Update(func(d Doc) error { d["daily_chat_web_attempts"] = n; return nil })
}

// SetDailyChatWebTimeout stores the first-turn wait in seconds (30..600).
func (s *Store) SetDailyChatWebTimeout(sec int) error {
	if sec < 30 || sec > 600 {
		return fmt.Errorf("timeout must be between 30 and 600 seconds")
	}
	return s.Update(func(d Doc) error { d["daily_chat_web_timeout"] = sec; return nil })
}

// SetSwitch stores one boolean toggle.
func (s *Store) SetSwitch(key string, on bool) error {
	if !switchKeys[key] {
		return fmt.Errorf("unknown switch %q", key)
	}
	return s.Update(func(d Doc) error { d[key] = on; return nil })
}

// SetAutoSwitchProducts stores the identities a 429 switch may move to.
func (s *Store) SetAutoSwitchProducts(list []string) ([]string, error) {
	var out []string
	for _, p := range list {
		ok := false
		for _, a := range autoSwitchAll {
			ok = ok || a == p
		}
		if !ok {
			return nil, fmt.Errorf("unknown identity %q (workbuddy, vscode or cli)", p)
		}
		dup := false
		for _, o := range out {
			dup = dup || o == p
		}
		if !dup {
			out = append(out, p)
		}
	}
	err := s.Update(func(d Doc) error { d["auto_switch_products"] = stringsToAny(out); return nil })
	return out, err
}

// CreditsRefreshHours is the TTL after which a balance is refreshed in the
// background (0 = never).
func (s *Store) CreditsRefreshHours() float64 {
	v := s.View()["credits_refresh_hours"]
	switch t := v.(type) {
	case float64:
		if t >= 0 {
			return t
		}
	case int:
		if t >= 0 {
			return float64(t)
		}
	default:
		if f, ok := numberFloat(v); ok && f >= 0 {
			return f
		}
	}
	return 12
}

// SetCreditsRefreshHours stores the credits refresh TTL.
func (s *Store) SetCreditsRefreshHours(h float64) error {
	if h < 0 || h > 24*30 {
		return errors.New("credits_refresh_hours must be between 0 and 720")
	}
	return s.Update(func(d Doc) error { d["credits_refresh_hours"] = h; return nil })
}

// ---------------------------------------------------------------- schedule

// DefaultSchedule are the hours (local time) the unattended jobs fire at.
// Every chore owns its grid: checkin is the CN check-in, report the CN
// chat-activity report, daily_chat the international daily activity (desktop
// chat plus the web-console session), keepalive the token sweep.
var DefaultSchedule = map[string][]int{
	"checkin":    {9, 21}, // CN daily check-in
	"report":     {9, 21}, // CN chat-activity report
	"daily_chat": {9, 21}, // INTL daily activity chat
	"travel":     {9, 21}, // kept for settings compatibility (unused)
	"keepalive":  {22},    // token keep-alive sweep
	"cat":        {1},     // kept for settings compatibility (unused)
}

func normalizeHours(v any) ([]int, bool) {
	var raw []any
	switch t := v.(type) {
	case []any:
		raw = t
	case string:
		for _, p := range strings.Split(t, ",") {
			raw = append(raw, strings.TrimSpace(p))
		}
	case []int:
		for _, h := range t {
			raw = append(raw, h)
		}
	default:
		return nil, false
	}
	seen := map[int]bool{}
	var out []int
	for _, x := range raw {
		h := 0
		if s, ok := x.(string); ok {
			n, err := strconv.Atoi(strings.TrimSpace(s))
			if err != nil {
				continue
			}
			h = n
		} else {
			h = intOf(x)
		}
		if h < 0 || h > 23 || seen[h] {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	sortInts(out)
	return out, len(out) > 0
}

func sortInts(l []int) {
	for i := 1; i < len(l); i++ {
		for j := i; j > 0 && l[j] < l[j-1]; j-- {
			l[j], l[j-1] = l[j-1], l[j]
		}
	}
}

// ScheduleHours returns the configured grid; a missing or invalid entry falls
// back to its default, so a hand-edited file can never stop the scheduler.
func (s *Store) ScheduleHours() map[string][]int {
	raw, _ := s.View()["schedule"].(map[string]any)
	out := map[string][]int{}
	for k, def := range DefaultSchedule {
		if h, ok := normalizeHours(raw[k]); ok {
			out[k] = h
		} else {
			out[k] = append([]int(nil), def...)
		}
	}
	return out
}

// SetScheduleHours stores a partial update; a supplied key must hold at least
// one valid hour.
func (s *Store) SetScheduleHours(patch map[string]any) (map[string][]int, error) {
	for k, v := range patch {
		if _, known := DefaultSchedule[k]; !known {
			continue
		}
		if _, ok := normalizeHours(v); !ok {
			return nil, fmt.Errorf("schedule.%s must contain hours 0-23", k)
		}
	}
	err := s.Update(func(d Doc) error {
		cur, _ := d["schedule"].(map[string]any)
		merged := map[string]any{}
		for k := range DefaultSchedule {
			if v, ok := patch[k]; ok {
				h, _ := normalizeHours(v)
				merged[k] = h
			} else if h, ok := normalizeHours(cur[k]); ok {
				merged[k] = h
			} else {
				merged[k] = DefaultSchedule[k]
			}
		}
		d["schedule"] = merged
		return nil
	})
	return s.ScheduleHours(), err
}

// SchedulerEnabled: the background jobs run (default on).
func (s *Store) SchedulerEnabled() bool {
	b, ok := s.View()["scheduler_enabled"].(bool)
	return !ok || b
}

// SetSchedulerEnabled switches the background jobs.
func (s *Store) SetSchedulerEnabled(on bool) error {
	return s.Update(func(d Doc) error { d["scheduler_enabled"] = on; return nil })
}
