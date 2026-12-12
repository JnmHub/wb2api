// Package realm holds the two upstream "exits" (international / China) and the
// pure helpers that decide which one a token, domain or model belongs to.
// It is a port of the realm-related parts of legacy wb_accounts.py and
// wb_identity.py.
package realm

import (
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
)

const (
	Intl = "intl"
	CN   = "cn"
	// CodeArts is the Huawei Cloud CodeArts Agent channel. It is a channel,
	// not a second region: snap-access has one commercial region (cn-north-4),
	// so the value names the vendor rather than an exit of one vendor.
	CodeArts = "codearts"
	// Raccoon is SenseTime's 小浣熊 (raccoon) channel. Like CodeArts it names a
	// vendor, not an exit: xiaohuanxiong.com has a single deployment.
	Raccoon = "raccoon"
	// Mistral is the mistral.ai channel. One host serves both credential
	// families (the $300 Vibe allowance and the $30 ordinary API allowance);
	// the pool keeps them in one realm and the key's scope decides which budget
	// a request may spend (see internal/upstream/mistral).
	Mistral = "mistral"
	// GoogleAIPlan is the Google AI Ultra plan OAuth channel (per-user quota
	// Interactions API with PKCE + DPoP, mirroring anomalyco/opencode).
	GoogleAIPlan = "google-ai-plan"
	MistralVibe  = "mistral-vibe"
)

// GoogleAIPlanDefaultBase is Google's Interactions API root for per-user quota.
const GoogleAIPlanDefaultBase = "https://generativelanguage.googleapis.com/v1beta"

// GoogleAIPlanBase resolves the Google AI Ultra plan endpoint base, honoring
// WB_GOOGLE_AI_PLAN_BASE when set.
func GoogleAIPlanBase() string {
	if base := strings.TrimRight(strings.TrimSpace(os.Getenv("WB_GOOGLE_AI_PLAN_BASE")), "/"); base != "" {
		return base
	}
	return GoogleAIPlanDefaultBase
}

// CodeArtsChatBase is the snap-access endpoint of the CodeArts Agent channel.
// It lives here (not in the client package) so identity.Endpoint can resolve a
// channel without importing its HTTP client.
const CodeArtsChatBase = "https://snap-access.cn-north-4.myhuaweicloud.com"

// RaccoonChatBase is the LLM gateway root of the raccoon channel. The chat
// endpoint is {RaccoonChatBase}/chat/completions, so the base already carries
// the /api/web/llm/v2 prefix (mirrors the upstream client's DEFAULT_LLM_BASE).
const RaccoonChatBase = "https://xiaohuanxiong.com/api/web/llm/v2"

// RaccoonLLMBase resolves the shared base for Raccoon chat and discovery.
func RaccoonLLMBase() string {
	if base := strings.TrimRight(strings.TrimSpace(os.Getenv("WB_RACCOON_LLM_BASE")), "/"); base != "" {
		return base
	}
	return RaccoonChatBase
}

// MistralLLMBase resolves the mistral root, honouring WB_MISTRAL_BASE so an
// operator can point the channel at a proxy or a staging host. identity.Endpoint
// needs it: a channel whose host nothing resolves falls through to the
// WorkBuddy exit and every call answers "404 Route Not Found".
func MistralLLMBase() string {
	if base := strings.TrimRight(strings.TrimSpace(os.Getenv("WB_MISTRAL_BASE")), "/"); base != "" {
		return base
	}
	return MistralChatBase
}

// RaccoonOrigin is the raccoon main site: balance, check-in trigger, signup
// grants, the authorize page and the auth API all live under this origin.
const RaccoonOrigin = "https://xiaohuanxiong.com"

// Family groups realms by upstream vendor. Every WorkBuddy-only behaviour
// (check-in tasks, growth tasks, identity headers, product catalogue) is gated
// on Family instead of a realm string comparison, so a new channel never
// silently inherits WorkBuddy behaviour.
func Family(r string) string {
	if r == MistralVibe {
		return MistralVibe
	}
	if r == CodeArts {
		return "codearts"
	}
	if r == Raccoon {
		return "raccoon"
	}
	if r == Mistral {
		return "mistral"
	}
	if r == GoogleAIPlan {
		return "google-ai-plan"
	}
	if IsCustom(r) {
		return "custom"
	}
	return "workbuddy"
}

// SameFamily reports whether two realms are served by the same upstream; a
// model-exclusivity verdict only applies inside one family.
func SameFamily(a, b string) bool { return Family(a) == Family(b) }

// IsBuiltIn reports whether r is one of the built-in channels.
func IsBuiltIn(r string) bool {
	switch strings.ToLower(strings.TrimSpace(r)) {
	case Intl, CN, CodeArts, Raccoon, Mistral, GoogleAIPlan, MistralVibe:
		return true
	}
	return false
}

// IsCodeArts reports whether r is the Huawei Cloud CodeArts channel.
func IsCodeArts(r string) bool { return r == CodeArts }

// IsRaccoon reports whether r is the SenseTime 小浣熊 channel.
func IsRaccoon(r string) bool { return r == Raccoon }

// IsMistral reports whether r is the mistral.ai channel.
func IsMistral(r string) bool { return r == Mistral }

// IsGoogleAIPlan reports whether r is the Google AI Ultra plan OAuth channel.
func IsGoogleAIPlan(r string) bool { return r == GoogleAIPlan }

// NeedsTokenRefresh reports whether a channel's credential has an expiry a
// background refresher may renew. Opaque API keys (mistral, custom) and IAM
// tokens (raccoon) do not: the pool must not park them on "token expires soon".
func NeedsTokenRefresh(r string) bool {
	return r != MistralVibe && !IsRaccoon(r) && !IsMistral(r) && !IsCustom(r)
}

// CustomInfo is the minimal metadata the realm package needs for a registered
// custom OpenAI-compatible channel.
type CustomInfo struct {
	ID              string
	Name            string
	DefaultBaseURL  string
	DefaultInflight int
}

var customChannels atomic.Pointer[map[string]CustomInfo]

var customIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,31}$`)

// ValidCustomID reports whether id is an acceptable slug for a custom channel.
func ValidCustomID(id string) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	if !customIDRe.MatchString(id) {
		return false
	}
	if IsBuiltIn(id) || id == "all" || id == "global" || id == "default" {
		return false
	}
	return true
}

// SetCustomChannels replaces the live custom-channel registry.
func SetCustomChannels(list []CustomInfo) {
	m := make(map[string]CustomInfo, len(list))
	for _, c := range list {
		id := strings.ToLower(strings.TrimSpace(c.ID))
		if !ValidCustomID(id) {
			continue
		}
		c.ID = id
		if strings.TrimSpace(c.Name) == "" {
			c.Name = id
		}
		c.DefaultBaseURL = strings.TrimRight(strings.TrimSpace(c.DefaultBaseURL), "/")
		if c.DefaultInflight < 0 {
			c.DefaultInflight = 0
		}
		m[id] = c
	}
	customChannels.Store(&m)
}

// CustomChannel returns the registered custom channel metadata, if any.
func CustomChannel(r string) (CustomInfo, bool) {
	p := customChannels.Load()
	if p == nil {
		return CustomInfo{}, false
	}
	c, ok := (*p)[strings.ToLower(strings.TrimSpace(r))]
	return c, ok
}

// CustomChannels returns all registered custom channels sorted by ID.
func CustomChannels() []CustomInfo {
	p := customChannels.Load()
	if p == nil || len(*p) == 0 {
		return nil
	}
	out := make([]CustomInfo, 0, len(*p))
	for _, c := range *p {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// IsCustom reports whether r is a registered custom channel.
func IsCustom(r string) bool {
	if r == "" || IsBuiltIn(r) {
		return false
	}
	_, ok := CustomChannel(r)
	return ok
}

// AllRealms returns the built-in channels followed by registered custom ones.
func AllRealms() []string {
	out := []string{Intl, CN, CodeArts, Raccoon, Mistral, GoogleAIPlan, MistralVibe}
	for _, c := range CustomChannels() {
		out = append(out, c.ID)
	}
	return out
}

// DefaultGoogleAIPlanInflight is the default per-account concurrency cap for
// Google AI Ultra plan OAuth accounts. WB_GOOGLE_AI_PLAN_INFLIGHT overrides it.
const DefaultGoogleAIPlanInflight = 4

// GoogleAIPlanInflight resolves the channel's per-account ceiling.
func GoogleAIPlanInflight() int {
	return intFromEnv("WB_GOOGLE_AI_PLAN_INFLIGHT", DefaultGoogleAIPlanInflight)
}

// DefaultRaccoonInflight is how many turns one raccoon account may run at
// once. The upstream has no session-lease endpoint, so this is purely a local
// politeness ceiling: two in-flight turns keep latency sane without tripping
// rate limits. WB_RACCOON_INFLIGHT overrides it (0 or negative = no ceiling).
const DefaultRaccoonInflight = 2

// RaccoonInflight resolves the raccoon channel's per-account ceiling.
func RaccoonInflight() int {
	return intFromEnv("WB_RACCOON_INFLIGHT", DefaultRaccoonInflight)
}

// intFromEnv reads an integer override, falling back to def when the value is
// absent or unparsable.
func intFromEnv(name string, def int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return n
}

// DefaultCodeArtsInflight is how many turns one CodeArts account may run at
// once. The channel tolerates roughly three parallel chats; beyond that the
// upstream starts rejecting or serialising. WB_CODEARTS_INFLIGHT overrides it
// (0 or negative removes the channel ceiling).
const DefaultCodeArtsInflight = 3

// CodeArtsInflight resolves the channel's per-account ceiling.
func CodeArtsInflight() int {
	raw := strings.TrimSpace(os.Getenv("WB_CODEARTS_INFLIGHT"))
	if raw == "" {
		return DefaultCodeArtsInflight
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return DefaultCodeArtsInflight
	}
	return n
}

// InflightFor resolves a channel's default per-account concurrency ceiling
// given a global fallback limit (e.g. WB_REDIS_INFLIGHT / -per-account-inflight).
//
// WorkBuddy channels inherit the global value; low-ceiling channels (CodeArts,
// Raccoon) narrow the global value with min(channel, global); high-concurrency
// channels with their own explicit capacity model (Mistral = 100, or custom
// channels with DefaultInflight > 0) honor their channel ceiling directly
// instead of being truncated down by WorkBuddy's smaller global default (e.g. 8).
func InflightFor(r string, global int) int {
	switch {
	case IsCodeArts(r):
		ch := CodeArtsInflight()
		if ch <= 0 {
			return global
		}
		if global <= 0 || ch < global {
			return ch
		}
		return global
	case IsRaccoon(r):
		ch := RaccoonInflight()
		if ch <= 0 {
			return global
		}
		if global <= 0 || ch < global {
			return ch
		}
		return global
	case IsMistral(r):
		if ch := MistralInflight(); ch > 0 {
			return ch
		}
		return global
	case r == MistralVibe:
		return MistralVibeInflight()
	case IsGoogleAIPlan(r):
		ch := GoogleAIPlanInflight()
		if ch <= 0 {
			return global
		}
		if global <= 0 || ch < global {
			return ch
		}
		return global
	case IsCustom(r):
		if c, ok := CustomChannel(r); ok && c.DefaultInflight > 0 {
			return c.DefaultInflight
		}
		return global
	default:
		return global
	}
}

// MistralVibeInflight mirrors the per-key process limit in the ACP bridge.
func MistralVibeInflight() int {
	if n := intFromEnv("VIBE_BRIDGE_MAX_PROCS", 8); n > 0 && n <= 10000 {
		return n
	}
	return 8
}

// DefaultMistralInflight is how many turns one mistral key may run at once.
// Live probes showed 64-150 simultaneous requests succeed without 429s under
// Mistral's 1000-2000 RPM ceilings; 100 is the built-in default and can be
// overridden via WB_MISTRAL_INFLIGHT or the settings page.
const DefaultMistralInflight = 100

// MistralInflight resolves the channel's per-account ceiling.
func MistralInflight() int {
	return intFromEnv("WB_MISTRAL_INFLIGHT", DefaultMistralInflight)
}

// Valid reports whether r is a known channel (built-in or registered custom).
// Callers that persist or accept a realm from a client should reject unknown
// values instead of letting realm.Get fall back to the international WorkBuddy
// exit.
func Valid(r string) bool {
	norm := strings.ToLower(strings.TrimSpace(r))
	if IsBuiltIn(norm) {
		return true
	}
	return IsCustom(norm)
}

// Config describes one upstream exit.
type Config struct {
	Name            string
	ChatUpstream    string
	BillingUpstream string
	Origin          string
	Domain          string
	InfoFilename    string
	CacheDirName    string
	HasCheckin      bool
}

// DefaultCNChatBase is the China exit's chat-side default base URL.
const DefaultCNChatBase = "https://copilot.tencent.com"

// CNChatBase resolves WB_CN_CHAT_UPSTREAM. ignored is the raw env value when it
// was present but not an http(s) URL (the caller logs a warning).
func CNChatBase() (base string, ignored string) {
	raw := strings.TrimSpace(os.Getenv("WB_CN_CHAT_UPSTREAM"))
	if raw == "" {
		return DefaultCNChatBase, ""
	}
	b := strings.TrimRight(raw, "/")
	scheme, host, ok := strings.Cut(b, "://")
	if !ok || host == "" || (scheme != "http" && scheme != "https") {
		return DefaultCNChatBase, raw
	}
	return b, ""
}

// Get returns the config for a realm; unknown realms fall back to Intl, as in
// the legacy get_realm_config. A caller that accepts a realm from a client must
// validate it with Valid first: the fallback is a migration rule for old
// account files, not a routing decision.
// MistralChatBase is the public Mistral API root; WB_MISTRAL_BASE overrides it
// inside internal/upstream/mistral.
const MistralChatBase = "https://api.mistral.ai"

func Get(r string) Config {
	if r == MistralVibe {
		return Config{Name: "Mistral Vibe", ChatUpstream: "vibe://local", InfoFilename: "mistral-vibe-auth.json", CacheDirName: ".mistral-vibe"}
	}
	if c, ok := CustomChannel(r); ok {
		return Config{
			Name:            c.Name,
			ChatUpstream:    c.DefaultBaseURL,
			BillingUpstream: c.DefaultBaseURL,
			Origin:          c.DefaultBaseURL,
			Domain:          "",
			InfoFilename:    c.ID + "-pool.json",
			CacheDirName:    "." + c.ID,
			HasCheckin:      false,
		}
	}
	if r == GoogleAIPlan {
		return Config{
			Name:            "Google AI Ultra",
			ChatUpstream:    GoogleAIPlanBase(),
			BillingUpstream: GoogleAIPlanBase(),
			Origin:          "https://generativelanguage.googleapis.com",
			Domain:          "",
			InfoFilename:    "google-ai-plan-auth.json",
			CacheDirName:    ".google-ai-plan",
			HasCheckin:      false,
		}
	}
	if r == Mistral {
		return Config{
			Name:            "Mistral (Vibe / Studio)",
			ChatUpstream:    MistralChatBase,
			BillingUpstream: MistralChatBase,
			Origin:          MistralChatBase,
			Domain:          "",
			InfoFilename:    "mistral-pool.json",
			CacheDirName:    ".mistral",
			// No daily grant and no check-in: the allowance is monthly and
			// granted by the subscription itself.
			HasCheckin: false,
		}
	}
	if r == Raccoon {
		return Config{
			Name:            "商汤小浣熊 (Raccoon)",
			ChatUpstream:    RaccoonLLMBase(),
			BillingUpstream: RaccoonOrigin,
			Origin:          RaccoonOrigin,
			Domain:          "",
			InfoFilename:    "raccoon-auth.json",
			CacheDirName:    ".raccoon",
			// Daily points are granted by the desktop "home" endpoint, which is
			// not a check-in verb; HasCheckin marks "this channel has a daily
			// task the scheduler may run", not "the same semantics as WorkBuddy".
			HasCheckin: true,
		}
	}
	if r == CodeArts {
		return Config{
			Name:            "华为云 CodeArts (China)",
			ChatUpstream:    CodeArtsChatBase,
			BillingUpstream: "https://codearts.huaweicloud.com",
			Origin:          "https://codearts.huaweicloud.com",
			Domain:          "",
			InfoFilename:    "codearts-auth.json",
			CacheDirName:    ".codearts",
			HasCheckin:      true,
		}
	}
	if r == CN {
		base, _ := CNChatBase()
		return Config{
			Name:            "国内版 (China)",
			ChatUpstream:    base,
			BillingUpstream: "https://www.codebuddy.cn",
			Origin:          "https://www.codebuddy.cn",
			Domain:          "copilot.tencent.com",
			InfoFilename:    "workbuddy-desktop.info",
			CacheDirName:    ".workbuddy",
			HasCheckin:      true,
		}
	}
	return Config{
		Name:            "国际版 (Global)",
		ChatUpstream:    "https://www.workbuddy.ai",
		BillingUpstream: "https://www.workbuddy.ai",
		Origin:          "https://www.workbuddy.ai",
		Domain:          "www.workbuddy.ai",
		InfoFilename:    "workbuddy-desktop-ai.info",
		CacheDirName:    ".workbuddy-ai",
		HasCheckin:      false,
	}
}

var (
	cnMarkers   = []string{"copilot.tencent.com", "codebuddy.cn", "workbuddy.cn"}
	intlMarkers = []string{"workbuddy.ai", "codebuddy.ai"}
)

func hasAny(s string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// Evidence inspects the token issuer, then the domain, for a realm hint.
// It returns "" when nothing identifies a realm (never guess).
func Evidence(token, domain string) string {
	iss := strings.ToLower(JWTIssuer(token))
	if hasAny(iss, cnMarkers) {
		return CN
	}
	if hasAny(iss, intlMarkers) {
		return Intl
	}
	dom := strings.ToLower(domain)
	if hasAny(dom, cnMarkers) {
		return CN
	}
	if hasAny(dom, intlMarkers) {
		return Intl
	}
	return ""
}

// Detect is Evidence with an Intl default.
func Detect(token, domain string) string {
	if e := Evidence(token, domain); e != "" {
		return e
	}
	return Intl
}

// DomainFor aligns a stored domain with the realm: a domain that names the
// other realm is replaced by this realm's canonical domain.
func DomainFor(r, domain string) string {
	dom := strings.TrimSpace(domain)
	other := cnMarkers
	if r == CN {
		other = intlMarkers
	}
	if dom != "" && !hasAny(strings.ToLower(dom), other) {
		return dom
	}
	return Get(r).Domain
}

// freeCapModels are the models whose 6004 window cap is persisted.
var freeCapModels = map[string]map[string]bool{
	Intl: {"hy4-preview-f": true, "hy3": true, "deepseek-v4.1-flash": true},
	CN:   {"hy4-preview-f": true, "hy3": true},
}

// IsFreeCapModel reports whether (realm, model) takes part in cap persistence.
func IsFreeCapModel(r, model string) bool {
	return model != "" && freeCapModels[r][model]
}

// NormaliseDisabledModels normalises a manual model deny-list: non-empty
// strings only, trimmed and lower-cased, de-duplicated, order preserved. Any
// non-list input yields an empty list.
func NormaliseDisabledModels(raw any) []string {
	out := []string{}
	list, ok := raw.([]any)
	if !ok {
		if sl, ok2 := raw.([]string); ok2 {
			list = make([]any, len(sl))
			for i, s := range sl {
				list[i] = s
			}
		} else {
			return out
		}
	}
	seen := map[string]bool{}
	for _, item := range list {
		s, ok := item.(string)
		if !ok {
			continue
		}
		m := strings.ToLower(strings.TrimSpace(s))
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	return out
}

var intlOnly = map[string]bool{
	"gpt-6-astra": true, "gpt-5.6-sol": true, "gpt-5.6-terra": true, "gpt-5.6-luna": true,
	"gpt-5.5": true, "gpt-5.4": true, "gpt-5.3-codex": true, "gemini-3.5-flash": true, "grok-4.7": true,
}

var cnOnly = map[string]bool{
	"deepseek-v4-pro": true, "minimax-m3": true, "minimax-m2.7": true, "minimax-m2.5": true,
	"glm-5.1": true, "glm-5.0-turbo": true, "glm-4.6v": true,
	"kimi-k3-1": true, "kimi-k2.7": true, "kimi-k2-thinking": true,
	"hy3-x": true, "hy4-preview-dev": true, "hy4-preview-x": true,
}

// DetectModelRealm maps a model id to the exit that serves it; models served by
// both exits resolve to current (the default / key-bound realm).
func DetectModelRealm(model, current string) string {
	if model == "" {
		return current
	}
	m := strings.ToLower(model)
	if intlOnly[m] || strings.HasPrefix(m, "gpt-") || strings.HasPrefix(m, "gemini-") {
		return Intl
	}
	if cnOnly[m] || strings.HasPrefix(m, "minimax-") || strings.HasPrefix(m, "deepseek-v4-pro") {
		return CN
	}
	return current
}

var intlExclusive = map[string]bool{
	"gpt-6-astra": true, "gpt-5.6-sol": true, "gpt-5.6-terra": true, "gpt-5.6-luna": true,
	"gpt-5.5": true, "gpt-5.4": true, "gpt-5.3-codex": true, "gemini-3.5-flash": true, "grok-4.7": true,
}

var cnExclusive = map[string]bool{
	"deepseek-v4-pro": true, "glm-5.1": true, "glm-5v-turbo": true,
	"kimi-k3-1": true, "kimi-k2.7": true, "minimax-m3": true,
	"hy3-x": true, "hy4-preview-dev": true, "hy4-preview-x": true,
}

// ExclusiveRealm is the exit that alone serves a model ("" when both do).
// Sending gpt-6-astra to the domestic exit (or deepseek-v4-pro to the
// international one) earns an opaque 403, so callers reject it up front.
func ExclusiveRealm(model string) string {
	if model == "" {
		return ""
	}
	m := strings.ToLower(model)
	if intlExclusive[m] || strings.HasPrefix(m, "gpt-") || strings.HasPrefix(m, "gemini-") {
		return Intl
	}
	if cnExclusive[m] || strings.HasPrefix(m, "minimax-") || strings.HasPrefix(m, "deepseek-v4-pro") {
		return CN
	}
	return ""
}
