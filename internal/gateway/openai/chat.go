// Package openai implements the OpenAI-compatible gateway endpoints.
//
// STATUS: /v1/chat/completions is functionally complete up to the pieces that
// need the model catalogue and the long tail of the account failure state
// machine (soft-rate ladder, circuit breaker, daily limits, session affinity);
// see docs/PROGRESS.md for the exact list.
package openai

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"wb2api/internal/codeartsync"
	"wb2api/internal/debuglog"
	"wb2api/internal/gateway/leak"
	"wb2api/internal/gateway/shape"
	"wb2api/internal/guards"
	"wb2api/internal/jsonx"
	"wb2api/internal/pool"
	"wb2api/internal/pricing"
	"wb2api/internal/quota"
	"wb2api/internal/risk"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream"
	"wb2api/internal/upstream/chathistory"
	"wb2api/internal/upstream/codearts"
	"wb2api/internal/upstream/identity"
	"wb2api/internal/usageest"
)

// ChatPath is the upstream chat endpoint.
const ChatPath = "/v2/chat/completions"

// TokenRefresher renews one account's token (see package refresh).
type TokenRefresher interface {
	Refresh(ctx context.Context, a *pool.Account) error
}

// Handler serves /v1/chat/completions.
// InflightLimiter is an optional cross-process per-account concurrency gate.
// A nil limiter keeps the local-only behavior.
type InflightLimiter interface {
	Acquire(ctx context.Context, accountID string, max int, member string) (func(), bool, error)
}

// WaitingInflightLimiter is implemented by limiters that can queue briefly for
// a slot instead of failing over as soon as an account is full.
type WaitingInflightLimiter interface {
	AcquireWait(ctx context.Context, accountID string, max int, member string, maxWait time.Duration) (func(), bool, error)
}

// SchedulerFeedback reports whether a warm account should be escaped because
// its recent TTFT/error feedback is poor.
type SchedulerFeedback interface {
	ShouldEscape(accountID string) bool
	Score(accountID string) (ttftMs, errRate float64, ok bool)
}

type Handler struct {
	Pool     *pool.Pool
	Up       *upstream.Manager
	Settings *settings.Store
	Log      *slog.Logger

	// Refresher renews a token after a 401 (nil = no refresh, rotate instead).
	Refresher TokenRefresher
	// Risk guards against upstream risk-control sweeps (nil = a default guard).
	Risk *risk.Guard
	// Degrade is the content-review fallback window for prompt modes.
	Degrade *shape.DegradeGate
	// Catalog supplies per-model defaults (nil = none).
	Catalog shape.Catalog
	// Pricing supplies user-overridden model prices (nil = built-in defaults only).
	Pricing *pricing.Store
	// Persist stores a changed account record (nil = memory only).
	Persist func(*accounts.Record) error

	// ModelWindows shares per-model cooldowns between replicas (nil = local
	// only). See sharedmodel.go.
	ModelWindows ModelWindowStore

	winMu    sync.Mutex
	winCache map[string]windowEntry

	// winPubMu throttles shared-window writes per account and model so an
	// upstream 429 storm cannot spawn one goroutine per attempt.
	winPubMu sync.Mutex
	winPubAt map[string]time.Time

	// UpstreamOverride replaces the realm's chat upstream (tests, mock).
	UpstreamOverride string
	// MaxBody is the request body ceiling (0 = 16 MiB).
	MaxBody int64
	// MaxAttempts bounds account failover per request (0 = 5).
	MaxAttempts int
	// FilterMode selects the leak filter policy (zero value = Precise).
	FilterMode leak.Mode
	// MaxHoldTime bounds how long the leak filter may withhold text (0 = 20s).
	MaxHoldTime time.Duration
	// OnUsage receives one event per request; must not block.
	OnUsage func(UsageEvent)
	// Limiter optionally enforces account concurrency across processes.
	Limiter InflightLimiter
	// SharedLimiter holds the connected Redis limiter even when redis_inflight
	// starts at 0 so the panel can toggle shared account limiting on/off live.
	SharedLimiter InflightLimiter
	// SharedLimitFailOpen explicitly trades cluster-wide concurrency safety for
	// availability during Redis failure. The default is fail closed.
	SharedLimitFailOpen bool
	// UsageReady rejects new upstream work when durable accounting is unavailable.
	UsageReady func() error
	// DownstreamWriteTimeout bounds each actual client write/flush. Zero uses
	// 30 seconds; negative explicitly disables it. It does not cap stream length.
	DownstreamWriteTimeout time.Duration
	// AccountInflight is the per-account limit used with Limiter (0 = off).
	AccountInflight int
	// AccountWait bounds how long a request queues on one full account after
	// the non-blocking probe found every ready account full (0 = fail over
	// immediately).
	AccountWait time.Duration
	// KeyLimiter optionally shares per-API-key concurrency across replicas.
	// Nil falls back to a local process gate.
	KeyLimiter KeyLimiter
	// FirstOutputTimeout bounds how long an upstream stream may stay silent
	// (or send only setup events) before the attempt is treated as failed and
	// another account is tried. Headers are held until semantic output exists.
	// Zero disables the guard.
	FirstOutputTimeout time.Duration
	// Sessions holds the Huawei channel's upstream conversation leases (nil =
	// the channel is used without session registration).
	Sessions *codeartsync.Sessions
	// sizeGate remembers measured request-size walls of the Huawei channel.
	sizeGate sizeGate
	// Sched optionally lets sticky routing escape a slow/error-prone account.
	Sched SchedulerFeedback
	// DefaultRealm is the fallback when CurrentRealm gives none (intl).
	DefaultRealm string
	// CurrentRealm returns the panel's active realm, used when neither the API
	// key, X-Realm nor ?realm= picks one (nil = DefaultRealm).
	CurrentRealm func() string
	// Guards refreshes the daily / reserve limits before each pick and explains
	// a fully parked pool (nil = no limits).
	Guards *guards.Scanner
	// Windows is the model-quota clock the 429 handler feeds and the scheduler
	// probes (nil = no window tracking).
	Windows *quota.Windows
	// Limits estimates the remaining 24h quota per (account, model); nil = off.
	Limits *usageest.Estimator
	// DebugLog captures full request/upstream-response traces for API keys with
	// debug mode enabled; nil = off.
	DebugLog *debuglog.Store

	keyCache   atomic.Pointer[keyCache]
	runtimeRev atomic.Uint64
	keyMu      sync.Mutex
	keyGates   map[string]*keyGate
	promptMu   sync.Mutex
	promptFile string
	promptMod  time.Time
	promptBody string
	riskOnce   sync.Once
	degOnce    sync.Once
	affOnce    sync.Once
	aff        affinityConfig
	egress     egressTracker
	sw         switchLog
}

func (h *Handler) affinity() affinityConfig {
	h.affOnce.Do(func() { h.aff = affinityFromEnv() })
	return h.aff
}

type keyCache struct {
	rev  uint64
	keys []settings.APIKey
}

// activeKeys returns the enabled API keys, re-parsed only when settings.json
// actually changed.
func (h *Handler) activeKeys() []settings.APIKey {
	rev := h.Settings.Rev()
	if c := h.keyCache.Load(); c != nil && c.rev == rev {
		return c.keys
	}
	keys := h.Settings.APIKeys(false)
	h.keyCache.Store(&keyCache{rev: rev, keys: keys})
	return keys
}

func (h *Handler) logger() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

func (h *Handler) guard() *risk.Guard {
	h.riskOnce.Do(func() {
		if h.Risk == nil {
			h.Risk = risk.NewGuard()
		}
	})
	return h.Risk
}

func (h *Handler) degrade() *shape.DegradeGate {
	h.degOnce.Do(func() {
		if h.Degrade == nil {
			h.Degrade = &shape.DegradeGate{}
		}
	})
	return h.Degrade
}

type apiError struct {
	Message     string `json:"message"`
	Type        string `json:"type"`
	Code        any    `json:"code,omitempty"`
	GatewayHint string `json:"gateway_hint,omitempty"`
	// RequestID is the gateway's own id for this call. It is the only reliable
	// way to find the matching usage record: the client sees it here and in the
	// X-Request-Id header.
	RequestID string `json:"request_id,omitempty"`
	// UpstreamCode carries the upstream business code (InferHub.*, TM.*) when
	// the failure came from the vendor, so "Bad Request" is not the only clue.
	UpstreamCode string `json:"upstream_code,omitempty"`
}

func writeError(w http.ResponseWriter, status int, msg, typ string) {
	writeErrorFields(w, status, msg, typ, "", "")
}

// writeErrorFields also reports the gateway request id and the upstream
// business code, so a client-side failure can be found in the usage ledger and
// told apart from other failures that share the same HTTP status.
func writeErrorFields(w http.ResponseWriter, status int, msg, typ, requestID, upstreamCode string) {
	writeCodedError(w, status, msg, typ, requestID, upstreamCode, status)
}

func writeCodedError(w http.ResponseWriter, status int, msg, typ, requestID, upstreamCode string, code any) {
	w.Header().Set("Content-Type", "application/json")
	if requestID != "" {
		w.Header().Set("X-Request-Id", requestID)
	}
	w.WriteHeader(status)
	b, _ := marshalNoEscape(map[string]apiError{"error": {
		Message: msg, Type: typ, Code: code, GatewayHint: gatewayHint(status, msg),
		RequestID: requestID, UpstreamCode: upstreamCode,
	}})
	_, _ = w.Write(append(b, '\n'))
}

// writeRateLimited answers 429 with Retry-After so clients back off.
func writeRateLimited(w http.ResponseWriter, wait int, message, detail string) {
	if wait < 1 {
		wait = 60
	}
	text := message
	if text == "" {
		text = fmt.Sprintf("upstream rate limit reached for this model; retry in %ds", wait)
		if detail != "" {
			text += " - " + truncate(detail, 200)
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Retry-After", strconv.Itoa(wait))
	w.WriteHeader(http.StatusTooManyRequests)
	b, _ := marshalNoEscape(map[string]any{"error": map[string]any{
		"message": text, "type": "rate_limit_error", "code": 429, "retry_after": wait}})
	_, _ = w.Write(append(b, '\n'))
}

// KeyRequired reports whether a key must be presented: any key is configured
// and the operator has not switched key checking off.
func (h *Handler) KeyRequired() bool {
	return h.Settings != nil && !h.Settings.AuthDisabled() && len(h.activeKeys()) > 0
}

// Authenticate returns the matched key (nil when auth is not required).
func (h *Handler) Authenticate(r *http.Request) (key *settings.APIKey, ok bool) {
	return h.authenticate(r)
}

func bearerOrAPIKey(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) >= 7 && strings.EqualFold(auth[:7], "bearer ") {
		if tok := strings.TrimSpace(auth[7:]); tok != "" {
			return tok
		}
	}
	if tok := strings.TrimSpace(r.Header.Get("x-api-key")); tok != "" {
		return tok
	}
	// Some clients send the raw key directly in Authorization without "Bearer ".
	if auth != "" && !strings.ContainsAny(auth, " \t") {
		return auth
	}
	return ""
}

// authenticate returns the matched key (nil when auth is not required and no
// configured key was presented). Even when auth_disabled is on, a presented
// valid key is still identified so per-key debug capture, per-key prompt rules,
// and usage attribution continue to work.
func (h *Handler) authenticate(r *http.Request) (key *settings.APIKey, ok bool) {
	keys := h.activeKeys()
	tok := bearerOrAPIKey(r)
	if tok != "" {
		for i := range keys {
			if keys[i].Enabled && keys[i].Key != "" && keys[i].Key == tok {
				return &keys[i], true
			}
		}
	}
	// The settings page's "关闭 API Key 校验" switch wins over any key: it is the
	// only way to run the gateway open on a trusted network.
	if h.Settings != nil && h.Settings.AuthDisabled() {
		return nil, true
	}
	if len(keys) == 0 {
		return nil, true
	}
	return nil, false
}

// extractSessionKey mirrors legacy extract_session_key.
func extractSessionKey(r *http.Request, payload *jsonx.Obj) string {
	for _, name := range []string{"X-Conversation-Id", "X-Wb-Conversation-Id", "Conversation-Id", "X-Session-Id", "X-Wb-Session-Id", "Session-Id"} {
		if v := r.Header.Get(name); v != "" {
			return strings.TrimSpace(v)
		}
	}
	for _, k := range []string{"conversation_id", "session_id", "prompt_cache_key"} {
		if v := payload.Get(k); jsonx.Truthy(v) {
			return strings.TrimSpace(jsonx.PyStr(v))
		}
	}
	if md, ok := payload.Get("metadata").(*jsonx.Obj); ok {
		for _, k := range []string{"conversation_id", "session_id", "prompt_cache_key"} {
			if v := md.Get(k); jsonx.Truthy(v) {
				return strings.TrimSpace(jsonx.PyStr(v))
			}
		}
	}
	return ""
}

// ---------------------------------------------------------------- per request

// request is the state of one client request across failover attempts.
type request struct {
	vibeMessages []byte
	vibeFallback bool
	r            *http.Request
	w            http.ResponseWriter
	start        time.Time
	payload      *jsonx.Obj
	model        string
	clientModel  string // the name the client asked for, when it is an alias or a chain head
	chain        []string
	chainPos     int
	keyAccounts  []string
	keyDenied    map[string]struct{}
	// keyMistralScope / mistralScope are the mistral budget a request may draw
	// from: the first is the API key's binding, the second the request's own
	// header (X-Mistral-Scope or ?scope=). Empty means "let the pool decide".
	keyMistralScope  string
	mistralScope     string
	mistralPreferred string
	// mistralSpent remembers which budgets this request already found empty, so
	// a 402 switches to the other allowance once instead of bouncing between
	// the two (see switchMistralScope).
	mistralSpent map[string]bool
	// mistralKeySpent tracks per-key spent budgets within one request so a
	// single key can fail over vibe <-> studio once without looping.
	mistralKeySpent map[string]map[string]bool
	// mistralOut caches prepared wire bodies per (wireModel, activeScope) so
	// key failovers within one turn do not re-sanitize/re-marshal large bodies.
	mistralOut map[string]outbound
	// Freeze truncation and its client usage policy across retries/tool rounds.
	historyChannel string
	historyLimits  chathistory.Limits
	openDesign     bool            // current attempt uses the OpenDesign wire format
	arrayTools     map[string]bool // Eco tools whose array parameters were wrapped for this attempt
	lastRetryAfter string          // upstream Retry-After header from the latest HTTP error
	historyReport  bool
	stream         bool
	keyID          string
	// isProbe marks a panel account test. A probe is a connectivity check with
	// a one word message: it must not pay for the operator's prompt injection,
	// and a multi-kilobyte preset must never decide whether an account is
	// healthy.
	isProbe             bool
	realm               string
	sessionKey          string
	unscopedSessionKey  string
	affinityObservation pool.AffinityObservation
	turnID              string // X-Conversation-Request-ID, one per user turn (all retries)
	vscodeConv          string
	shaped              *jsonx.Obj
	enc                 map[string]*encoded
	sink                sinkFunc // renders the upstream stream (nil = chat completions)
	page                *pool.Page
	maxTPS              float64
	at                  attemptState
	effortVal           string
	effortDone          bool
	anth                bool

	attemptBytes      int
	codeArtsDeadline  time.Time
	codeArtsAttempt   time.Duration
	codeArtsSessionID string
	requestID         string
	upstreamCode      string
	shape             *RequestShape
	toolNames         *codearts.ToolNameMap
	refreshed         map[string]bool
	degradedRetried   bool
	restrictedRot     int
	debug             *debugCapture
}

type encoded struct {
	removed int
	plain   []byte
	gz      []byte
}

func (h *Handler) promptText(cfg settings.PromptConfig) string {
	if cfg.Mode != "custom" && cfg.Mode != "append" {
		return ""
	}
	if cfg.File == "" {
		return shape.DefaultGatewayPrompt
	}
	h.promptMu.Lock()
	defer h.promptMu.Unlock()
	st, err := os.Stat(cfg.File)
	if err != nil {
		return "" // unreadable prompt file fails open to passthrough
	}
	if h.promptFile == cfg.File && h.promptMod.Equal(st.ModTime()) {
		return h.promptBody
	}
	b, err := os.ReadFile(cfg.File)
	if err != nil {
		return ""
	}
	h.promptFile, h.promptMod, h.promptBody = cfg.File, st.ModTime(), string(b)
	return h.promptBody
}

func (h *Handler) reshape(q *request) {
	// Same rule as channelPayload: a probe is never a conversation.
	if q.isProbe {
		q.shaped = shape.Build(q.payload, shape.Options{Catalog: h.Catalog})
		return
	}
	cfg := h.Settings.PromptConfig()
	res := cfg.ResolveForKey(q.realm, q.model, q.keyID, h.promptText)
	// A replacement rule owns the entire system prompt. shape.Build installs the
	// prompt first and sanitizes second, so leaving sanitization on would
	// neutralise the very body the rule just injected.
	sanitize := cfg.SanitizeFor(q.realm)
	if res.Replaced && strings.TrimSpace(res.Text) != "" {
		sanitize = shape.SanitizeOff
	}
	if q.debug != nil {
		q.debug.setPromptTrace(res, sanitize)
	}
	clean := shape.AgentCleanOptions{
		StripAgentUser:  res.StripAgentUser,
		KeepProjectDocs: res.KeepProjectDocs,
		ToolsMode:       res.ToolsMode,
	}
	q.shaped = shape.Build(q.payload, shape.Options{
		PromptMode: res.Mode, PromptText: res.Text,
		AgentClean:       &clean,
		Sanitize:         sanitize,
		Degraded:         h.degrade().Active(time.Now()),
		PreserveContract: preserveContract(),
		Catalog:          h.Catalog,
		Logf: func(f string, a ...any) {
			h.logger().Info(fmt.Sprintf(f, a...))
		},
	})
	q.enc = map[string]*encoded{}
	q.mistralOut = nil
}

// channelPayload applies per-channel system-prompt sanitization and inline
// prompt rules (channel / channel+model / api key) for non-WorkBuddy channels.
func (h *Handler) channelPayload(q *request, realmName string) *jsonx.Obj {
	if q == nil || q.payload == nil || h == nil || h.Settings == nil {
		if q == nil {
			return nil
		}
		return q.payload
	}
	// An account probe is a connectivity check, not a conversation. Forward it
	// exactly as built: no operator prompt, no sanitization. Otherwise testing a
	// Mistral account would ship the whole injected preset just to read "ok".
	if q.isProbe {
		return q.payload
	}
	cfg := h.Settings.PromptConfig()
	res := cfg.ResolveForKey(realmName, q.model, q.keyID, h.promptText)
	sanitize := cfg.SanitizeFor(realmName)
	if res.Replaced && strings.TrimSpace(res.Text) != "" {
		sanitize = shape.SanitizeOff
	}
	if q.debug != nil {
		q.debug.setPromptTrace(res, sanitize)
	}
	return shape.ApplyChannelPrompt(q.payload, res.Mode, res.Text, sanitize, shape.AgentCleanOptions{
		StripAgentUser:  res.StripAgentUser,
		KeepProjectDocs: res.KeepProjectDocs,
		ToolsMode:       res.ToolsMode,
	})
}

func preserveContract() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WB_PRESERVE_REQUEST_CONTRACT"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func gzipBytes(b []byte) []byte {
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	_, _ = zw.Write(b)
	_ = zw.Close()
	return buf.Bytes()
}

// bodyFor returns the encoded body for an identity: the official CLI drops a few
// fields and adds cache_retention, and the CLI and VSCode identities gzip. Each
// variant is encoded (and compressed) once per request, not once per attempt.
func (q *request) bodyFor(product string, limits chathistory.Limits) (*encoded, bool, error) {
	variant := "plain"
	if product == identity.ProductCLI {
		variant = "cli"
	}
	if e, ok := q.enc[variant]; ok {
		return e, product != identity.ProductDesktop, nil
	}
	obj := q.shaped
	if variant == "cli" {
		obj = q.shaped.Clone()
		for _, f := range identity.CLIBodyDropFields {
			obj.Delete(f)
		}
		obj.Set("cache_retention", identity.CLICacheRetention)
	}
	if variant != "cli" && limits != (chathistory.Limits{}) {
		obj = obj.Clone()
	}
	b, removed, err := limits.Marshal(obj, nil)
	if err != nil {
		return nil, false, err
	}
	e := &encoded{plain: b, removed: removed}
	q.enc[variant] = e
	return e, product != identity.ProductDesktop, nil
}

func (e *encoded) wire(gz bool) []byte {
	if !gz {
		return e.plain
	}
	if e.gz == nil {
		e.gz = gzipBytes(e.plain)
	}
	return e.gz
}

// ServeHTTP handles POST /v1/chat/completions.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Clients and reverse proxies probe the endpoint before the first real POST
	// (CORS preflight, a "test connection" button, a HEAD reachability check).
	// Answering those with 405 makes a healthy gateway look broken.
	if r.Method == http.MethodOptions {
		w.Header().Set("Allow", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-API-Key, Anthropic-Version")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		writeError(w, http.StatusMethodNotAllowed,
			"method "+r.Method+" is not allowed on "+r.URL.Path+": this endpoint only accepts POST",
			"invalid_request_error")
		return
	}
	start := time.Now()
	key, ok := h.authenticate(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "missing or invalid API key", "invalid_request_error")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, h.maxBody())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload too large", "invalid_request_error")
			return
		}
		writeError(w, http.StatusBadRequest, "cannot read request body", "invalid_request_error")
		return
	}
	if !utf8.Valid(body) {
		writeError(w, http.StatusBadRequest, "request body must be UTF-8", "invalid_request_error")
		return
	}
	payload, err := jsonx.UnmarshalObj(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "request body must be a JSON object", "invalid_request_error")
		return
	}
	h.run(w, r, start, key, payload, runOpts{rawBody: body})
}

// sinkFunc renders a successful upstream stream to the client.
type sinkFunc func(q *request, acc *pool.Account, cancel context.CancelFunc, idle time.Duration, body io.Reader)

// runOpts lets another endpoint reuse the chat pipeline (account selection,
// failover, identity, error handling) with its own request translation and
// response rendering.
type runOpts struct {
	forceStream     bool
	stream          bool
	sessionKey      string
	sink            sinkFunc
	anthropic       bool       // report errors in the Anthropic envelope
	responsesFormat *jsonx.Obj // original Responses text.format for OpenDesign
	rawBody         []byte
}

func (h *Handler) emit(ev UsageEvent) {
	if h.OnUsage != nil {
		h.OnUsage(ev)
	}
}

var traceTimings = os.Getenv("WB_TRACE") == "1"

// RiskHold is how long a realm is paused after an upstream risk-control wave.
func (h *Handler) RiskHold(realmName string) time.Duration { return h.guard().HoldRemaining(realmName) }
