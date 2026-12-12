package openai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"wb2api/internal/codeartsync"
	"wb2api/internal/debuglog"
	"wb2api/internal/gateway/ratelimit"
	"wb2api/internal/jsonx"
	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/risk"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream"
	"wb2api/internal/upstream/chathistory"
	"wb2api/internal/upstream/codearts"
	"wb2api/internal/upstream/custom"
	"wb2api/internal/upstream/googleai"
	"wb2api/internal/upstream/identity"
	"wb2api/internal/upstream/mistral"
	"wb2api/internal/upstream/mistralvibe"
	"wb2api/internal/upstream/raccoon"
)

// kind of the most recent failure, which decides how the final error is told.
type failKind int

const (
	failNone failKind = iota
	failHTTP
	failTransport
	failLocalNet
	failTLS
)

// attemptState is the failure bookkeeping of one client request across its
// failover attempts.
type attemptState struct {
	vibeLimits int
	tried      map[string]struct{}
	avoid      map[string]struct{}
	charged    map[string]bool // an account is charged at most once per request
	transient  int
	timeouts   int
	netHits    int
	skipped    int

	kind       failKind
	lastStatus int
	lastBody   []byte
	lastErr    error
	lastUID    string

	last429       bool
	last429Detail string
	last403Detail string

	// full holds accounts that were skipped because the cross-process slot
	// gate was full. They are only considered for the bounded wait phase after
	// every ready account has been probed once.
	full              map[string]*pool.Account
	waited            bool
	allFull           bool
	capacity          *admissionState
	admissionDeadline time.Time
}

// charge records a failure on an account at most once per request: a retry
// round re-picks the same account, and charging each time would push a briefly
// flaky account straight past the breaker.
func (q *request) charge(acc *pool.Account, msg string, unknown bool) {
	if q.at.charged[acc.UID] {
		return
	}
	q.at.charged[acc.UID] = true
	now := time.Now()
	if unknown {
		acc.NoteUnknownFailure(msg, now)
	} else {
		acc.NoteFailure(msg, now)
	}
}

func (q *request) demote(h *Handler, acc *pool.Account) {
	if q.sessionKey != "" {
		h.Pool.Affinity().Demote(q.sessionKey, acc.UID)
	}
}

// httpErr reports an error in the style of the endpoint being served.
func (q *request) httpErr(status int, msg, typ string) {
	if q.debug != nil {
		q.debug.setFinalError(status, msg)
	}
	if q.requestID != "" {
		q.w.Header().Set("X-Request-Id", q.requestID)
	}
	if q.anth {
		writeAnthropicError(q.w, status, msg)
		return
	}
	writeErrorFields(q.w, status, msg, typ, q.requestID, q.upstreamCode)
}

// rateErr answers 429 with Retry-After in the endpoint's style.
func (q *request) rateErr(wait int, message, detail string) {
	if q.debug != nil {
		msg := message
		if msg == "" {
			msg = detail
		}
		q.debug.setFinalError(http.StatusTooManyRequests, msg)
	}
	if q.anth {
		writeAnthropicRateLimited(q.w, wait, message, detail)
		return
	}
	writeRateLimited(q.w, wait, message, detail)
}

// run serves one parsed request: payload is a chat-completions body.
func (h *Handler) run(w http.ResponseWriter, r *http.Request, start time.Time, key *settings.APIKey, payload *jsonx.Obj, opts runOpts) {
	h.syncRuntime()
	r, stopLatency := startLatency(r, start)
	defer stopLatency()
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	if owner, ok := h.activeLimiter().(leaseLossAware); ok {
		ctx = owner.WithLeaseLoss(ctx, cancel)
	}
	if owner, ok := h.KeyLimiter.(leaseLossAware); ok {
		ctx = owner.WithLeaseLoss(ctx, cancel)
	}
	r = r.WithContext(ctx)
	q := &request{r: r, w: w, start: start, payload: payload, refreshed: map[string]bool{}, anth: opts.anthropic}
	if key != nil && key.Debug && h.DebugLog != nil {
		q.debug = newDebugCapture(r, key, opts.rawBody, start, h.Settings.DebugFilter())
		defer q.finishDebug(h.DebugLog)
	}
	defer h.recordAdmissionWait(q)
	q.at.tried = map[string]struct{}{}
	q.at.charged = map[string]bool{}
	q.at.full = map[string]*pool.Account{}
	pinned := PinnedFrom(r.Context())
	if key != nil && key.BoundRealmMissing != "" {
		q.httpErr(http.StatusForbidden, "API Key 绑定的渠道已不存在或已被删除。", "permission_error")
		return
	}
	if key != nil && strings.TrimSpace(key.Realm) != "" {
		bound := strings.ToLower(strings.TrimSpace(key.Realm))
		if !realm.Valid(bound) {
			q.httpErr(http.StatusForbidden, "API Key 绑定的渠道已不存在或已被删除。", "permission_error")
			return
		}
	}
	q.realm = h.targetRealm(r, key)
	if q.realm == realm.MistralVibe && opts.anthropic {
		q.vibeMessages = opts.rawBody
	}
	// Mistral, Google AI Ultra and custom channels are non-WorkBuddy endpoints:
	// the WorkBuddy "background" hint and system-prompt shaping must not touch them.
	if q.realm != realm.MistralVibe && !realm.IsRaccoon(q.realm) && !realm.IsMistral(q.realm) && !realm.IsGoogleAIPlan(q.realm) && !realm.IsCustom(q.realm) {
		applyBackgroundAlias(payload, h.logger())
	}
	q.model, _ = payload.Get("model").(string)
	// A client-facing alias resolves before every check, so the deny-list, the
	// key's model filter, realm rules and the upstream call all see the real id.
	if h.Settings != nil {
		if real, ok := h.Settings.ResolveModelAlias(q.model); ok {
			q.clientModel = q.model
			q.model = real
			payload.Set("model", real)
		}
	}
	// The local model deny-list: refuse before touching the upstream (legacy
	// is_model_banned), in whatever envelope the endpoint speaks.
	if h.Settings != nil && (h.Settings.ModelBanned(q.model) ||
		(realm.IsRaccoon(q.realm) && h.Settings.ModelBanned(raccoon.WireName(q.model))) ||
		(realm.IsMistral(q.realm) && h.Settings.ModelBanned(mistral.WireName(q.model)))) {
		q.httpErr(http.StatusBadRequest,
			fmt.Sprintf("模型 %s 已被本机代理封锁（依 ALLOWED_MODELS / BANNED_SUBSTRING 设定）。", q.model),
			"invalid_request_error")
		return
	}
	q.stream = jsonx.Truthy(payload.Get("stream"))
	if opts.forceStream {
		q.stream = opts.stream
	}
	q.sink = opts.sink
	if key != nil {
		q.keyID = key.ID
		if key.Restricted() {
			q.keyAccounts = key.Accounts
			q.keyDenied = h.accountsDeniedFor(key.Accounts)
			if pinned != nil && !key.AllowsAccount(pinned.UID) {
				q.httpErr(http.StatusForbidden,
					fmt.Sprintf("API Key %s 无权使用账号 %s。", key.Name, pinned.UID), "permission_error")
				return
			}
		}
	}
	if realm.IsCodeArts(q.realm) {
		budget := codeArtsWaitBudget(payload)
		q.codeArtsDeadline, q.codeArtsAttempt = time.Now().Add(budget.total), budget.attempt
	}
	if key != nil {
		q.keyID = key.ID
		if msg := crossRealmMessage(q.model, q.realm, key); msg != "" {
			q.httpErr(http.StatusBadRequest, msg, "invalid_request_error")
			return
		}
		if !key.AllowsModel(q.model) {
			q.httpErr(http.StatusBadRequest, keyModelMessage(key, q.model), "invalid_request_error")
			return
		}
	} else if msg := crossRealmMessage(q.model, q.realm, nil); msg != "" {
		q.httpErr(http.StatusBadRequest, msg, "invalid_request_error")
		return
	}
	if realm.IsRaccoon(q.realm) {
		h.normaliseModelName(q)
		// Unknown models are silently served by the upstream's default model.
		if h.raccoonRejectsModel(q, pinned) {
			q.httpErr(http.StatusBadRequest,
				fmt.Sprintf("model %q is not available on the selected raccoon route; GET /v1/models?realm=raccoon lists the channel's models", q.viewModel()),
				"invalid_request_error")
			return
		}
	}
	if realm.IsCustom(q.realm) {
		ch, ok := h.customChannel(q.realm)
		if ok && !ch.Enabled {
			q.httpErr(http.StatusServiceUnavailable,
				fmt.Sprintf("自定义渠道 %s 已停用。", ch.Name),
				"invalid_request_error")
			return
		}
		if ok && ch.PlatformType == custom.PlatformOpenDesign && opts.sink == nil {
			removed := custom.RemoveOpenDesignEmptyUserHistory(payload)
			if q.debug != nil {
				q.debug.entry.RemovedEmptyUserCount = len(removed)
				q.debug.entry.RemovedEmptyUserIndices = removed
			}
		}
		if ok && ch.PlatformType == custom.PlatformOpenDesign && opts.forceStream {
			payload.Set("stream", q.stream)
			if q.stream {
				payload.Set("stream_options", map[string]any{"include_usage": true})
			}
			if opts.responsesFormat != nil && !payload.Has("response_format") {
				payload.Set("response_format", opts.responsesFormat)
			}
		}
	}
	if realm.IsMistral(q.realm) {
		q.mistralScope = mistral.ScopeName(mistralScopeRequest(r, payload))
		if key != nil {
			q.keyMistralScope = mistral.ScopeName(key.MistralScope)
		}
		if h.mistralRejectsModel(q, pinned) {
			q.httpErr(http.StatusBadRequest,
				fmt.Sprintf("model %q is not available on the selected mistral route; GET /v1/models?realm=mistral lists the channel's models", q.viewModel()),
				"invalid_request_error")
			return
		}
	}
	if realm.IsGoogleAIPlan(q.realm) {
		if h.googleAIRejectsModel(q) {
			q.httpErr(http.StatusBadRequest,
				fmt.Sprintf("model %q is not available on the google-ai-plan route; GET /v1/models?realm=google-ai-plan lists the channel's models", q.viewModel()),
				"invalid_request_error")
			return
		}
	}
	if h.UsageReady != nil {
		if err := h.UsageReady(); err != nil {
			h.logger().Error("durable usage admission unavailable", "err", err)
			w.Header().Set("Retry-After", "1")
			q.httpErr(http.StatusServiceUnavailable, "usage accounting temporarily unavailable; retry later", "server_error")
			return
		}
	}
	q.turnID = identity.NewTurnRequestID()
	q.requestID = q.turnID
	// The streaming path only has the *http.Request: attach the id to its
	// context before any response byte is written, so a failure inside the
	// stream can still be recorded against the id the client was given.
	q.r = q.r.WithContext(context.WithValue(q.r.Context(), requestMetaKey{}, &requestMeta{id: q.requestID}))
	q.w.Header().Set("X-Request-Id", q.requestID)
	if key != nil {
		// Count local unlimited requests too, so enabling a cap does not forget
		// work that started while the key's limit was disabled.
		keyWaitStart := time.Now()
		release, ok, keyErr := h.acquireKeyResult(r.Context(), key.ID, q.turnID, key.ConcurrencyLimit)
		addKeyWait(r.Context(), time.Since(keyWaitStart))
		if keyErr != nil {
			w.Header().Set("Retry-After", "1")
			q.httpErr(http.StatusServiceUnavailable, "shared concurrency service temporarily unavailable", "server_error")
			return
		}
		if !ok {
			if r.Context().Err() != nil {
				return
			}
			w.Header().Set("Retry-After", "1")
			q.httpErr(http.StatusTooManyRequests,
				fmt.Sprintf("API Key %s 的并发上限为 %d，请稍后重试。", key.Name, key.ConcurrencyLimit),
				"rate_limit_error")
			return
		}
		defer release()
	}
	if q.stream {
		q.maxTPS = h.streamTPS(key)
	}
	// Per-key concurrency is enforced through Redis when configured, otherwise
	// by a local gate; account slots are enforced by the optional Redis limiter
	// and the scheduler.
	q.sessionKey = extractSessionKey(r, payload)
	if opts.sessionKey != "" {
		q.sessionKey = opts.sessionKey
	}
	if realm.IsCodeArts(q.realm) {
		if explicit := codeArtsSessionKey(r, payload); explicit != "" {
			q.sessionKey = explicit
		}
	}
	q.vscodeConv = identity.NewMessageID()
	if q.realm == realm.MistralVibe || realm.IsCodeArts(q.realm) || realm.IsRaccoon(q.realm) || realm.IsMistral(q.realm) || realm.IsGoogleAIPlan(q.realm) || realm.IsCustom(q.realm) {
		q.shaped = q.payload
	} else {
		h.reshape(q)
		h.applyEffortMap(q)
	}
	// No client session id: derive one from the conversation's stable head so
	// every turn lands on the account that already holds its prefix. The head
	// comes from the client payload, not the reshaped body: gateway prompt
	// modes (append/custom, degrade) rewrite the system message for every
	// conversation at once, and hashing the rewritten body would evict every
	// conversation from its warm account on such a change.
	if q.sessionKey == "" {
		msgs, _ := payload.Get("messages").([]any)
		if len(msgs) == 0 {
			msgs, _ = q.shaped.Get("messages").([]any)
		}
		q.sessionKey, q.page = h.affinity().route(msgs)
	}
	q.unscopedSessionKey = q.sessionKey
	h.scopeCodeArtsSession(q)
	var recent []string
	if q.sessionKey != "" {
		recent, q.affinityObservation = h.Pool.Affinity().ObserveContext(r.Context(), q.sessionKey)
	}
	if h.Sched != nil && q.sessionKey != "" && !realm.IsCodeArts(q.realm) {
		for _, uid := range recent {
			if h.Sched.ShouldEscape(uid) {
				if q.at.avoid == nil {
					q.at.avoid = map[string]struct{}{}
				}
				q.at.avoid[uid] = struct{}{}
			}
		}
	}
	if h.Guards != nil {
		h.Guards.Apply(false)
	}
	// Remaining-usage priority (opt-in): push the estimate's weights into the
	// pool before the first pick; when off, clear any weights left behind.
	if h.Limits != nil {
		if h.Settings.RemainingPriority() {
			h.Pool.ApplyRemainingSnapshot(h.Limits.ScheduleSnapshot())
		} else {
			h.Pool.ApplyRemainingSnapshot(nil)
		}
	}

	if rem := h.guard().HoldRemaining(q.realm); rem > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(rem.Seconds())+1))
		h.emitWithLatency(q.r.Context(), UsageEvent{At: start, Model: q.model, KeyID: q.keyID, Stream: q.stream, Outcome: "failed", Status: http.StatusTooManyRequests, Elapsed: time.Since(start)})
		q.httpErr(http.StatusTooManyRequests, risk.HoldMessage(rem), "rate_limit_error")
		return
	}

	autoSwitch := h.Settings.AutoSwitchProduct() && pinned == nil
	max := h.maxAttempts()
	if autoSwitch {
		max += maxProductSwitches
	}
	if pinned != nil {
		// a pinned route is served by that one account alone, with no failover
		ref := pinnedRef(r)
		if pinned.Realm != q.realm {
			q.httpErr(http.StatusConflict, fmt.Sprintf("pinned account '%s' belongs to realm %s, request targets %s", ref, pinned.Realm, q.realm), "invalid_request_error")
			return
		}
		if !pinned.HealthReady(q.model, time.Now()) {
			q.httpErr(http.StatusServiceUnavailable, fmt.Sprintf("pinned account '%s' is not usable right now: %s", ref, pinned.UnavailableReason(q.model, time.Now())), "invalid_request_error")
			return
		}
		max = 1
	}
	var forced *pool.Account // retry the same account (after refresh / prompt degrade)
	fallbackTried := false
	for {
		aborted := false
		if realm.IsRaccoon(q.realm) {
			h.normaliseModelName(q)
		}
		h.scopeCodeArtsSession(q)
		// Adopt windows other replicas learned for this model, so a cooldown is
		// cluster-wide instead of per process. A chain step is forced fresh:
		// the model just changed.
		h.refreshSharedWindows(q.r.Context(), q.realm, q.model, h.Pool.RealmAccounts(q.realm), q.chainPos > 0)
		for attempt := 0; attempt < max+2; attempt++ {
			if r.Context().Err() != nil {
				return
			}
			if !q.codeArtsDeadline.IsZero() && time.Until(q.codeArtsDeadline) <= 0 {
				h.codeArtsTimeout(q)
				return
			}
			h.startAdmission(q)
			acc := forced
			forced = nil
			slotHeld := false
			release := func() {}
			if acc == nil {
				if len(q.at.tried) >= max+q.at.vibeLimits {
					break
				}
				if pinned != nil {
					acc = pinned
					if acc.AtCapacity(h.accountLimit(acc)) {
						q.at.allFull = true
						q.at.full = map[string]*pool.Account{acc.UID: acc}
						if !q.at.waited && h.accountWait() > 0 {
							wa, rel, ok := h.waitForFullAccount(q)
							if ok {
								acc, release, slotHeld = wa, rel, true
							}
						}
						if h.admissionFailed(q) {
							return
						}
						if !slotHeld {
							break
						}
					}
				} else {
					acc = h.pickAccount(q)
				}
				if h.admissionFailed(q) {
					return
				}
				if acc == nil {
					// Local capacity is checked atomically after selection, so a
					// concurrently saturated account may not have been recorded.
					if pinned == nil {
						for _, full := range h.Pool.Full(q.realm, q.model, h.realmLimit(q.realm)) {
							if _, tried := q.at.tried[full.UID]; tried {
								continue
							}
							if !h.routeAllows(q, full) || !accountAllowsModel(full.Record(), q.model) {
								continue
							}
							if q.at.full == nil {
								q.at.full = map[string]*pool.Account{}
							}
							q.at.full[full.UID] = full
						}
						if len(q.at.full) > 0 {
							q.at.allFull = true
						}
					}
					// Every ready account has now been probed once. Only now
					// is it safe to queue: a free account must win before we
					// wait on a full one.
					if pinned == nil && !q.at.waited && len(q.at.full) > 0 && h.accountWait() > 0 {
						if wa, rel, ok := h.waitForFullAccount(q); ok {
							acc, release, slotHeld = wa, rel, true
							q.at.waited = true
							delete(q.at.full, wa.UID)
						}
					}
				}
				if h.admissionFailed(q) {
					return
				}
				if acc == nil {
					// transient trouble: give the pool a moment and go round again
					if !q.at.allFull && q.at.transient > 0 && attempt < max+1 {
						clear(q.at.tried)
						if !sleepCtx(r.Context(), minDur(time.Duration(1500*q.at.transient)*time.Millisecond, 3*time.Second)) {
							return
						}
						continue
					}
					break
				}
			}
			q.at.tried[acc.UID] = struct{}{}
			q.at.lastUID = acc.UID
			if !slotHeld && h.activeLimiter() != nil && h.accountLimit(acc) > 0 {
				var rel func()
				var ok bool
				var lerr error
				rel, ok, lerr = h.acquireAccount(q, acc)
				if lerr != nil {
					if rel != nil {
						rel()
						rel = nil
					}
					if r.Context().Err() != nil {
						return
					}
					if !h.sharedLimitFailOpen() {
						q.at.capacity.err = lerr
						h.admissionFailed(q)
						return
					}
					h.logger().Warn("account limiter unavailable; explicit local fallback", "account", short(acc.UID), "err", lerr)
				} else if !ok {
					// Pinned routes cannot fail over, so they are the one case
					// where waiting on the selected account is correct. For
					// ordinary routing we first probe every other free account.
					if pinned != nil && h.accountWait() > 0 && !q.at.waited {
						h.noteAccountFull(q, acc)
						if wa, wr, acquired := h.waitForFullAccount(q); acquired {
							acc, rel, ok, slotHeld = wa, wr, true, true
						}
						if h.admissionFailed(q) {
							return
						}
					}
					if !ok {
						// The account is full in another process. Do not spend
						// a failover attempt on it; remember it for the wait
						// phase and let the picker try another ready account.
						h.noteAccountFull(q, acc)
						q.at.skipped++
						if pinned != nil {
							q.at.allFull = true
							break // owner already probed/waited; never loop over the realm
						}
						if q.at.skipped > h.Pool.Len()+max {
							q.at.allFull = true
							break
						}
						attempt--
						continue
					}
				}
				if rel != nil {
					release = rel
				}
			}
			localRelease, localOK := func() {}, true
			if !slotHeld { // the bounded wait already reserved both slots
				localRelease, localOK = acc.TryAcquire(h.accountLimit(acc))
			}
			if !localOK {
				release()
				h.noteAccountFull(q, acc)
				q.at.skipped++
				if pinned != nil {
					q.at.allFull = true
					break
				}
				if q.at.skipped > h.Pool.Len()+max {
					q.at.allFull = true
					break
				}
				attempt--
				continue
			}
			if r.Context().Err() != nil {
				localRelease()
				release()
				return
			}
			if !h.routeAllows(q, acc) || !acc.HealthReady(q.model, time.Now()) || !accountAllowsModel(acc.Record(), q.model) {
				// A guard/cooldown may change while shared admission is in I/O.
				// Never dispatch on the stale selection; neither slot may leak.
				localRelease()
				release()
				continue
			}
			h.endAdmission(q)
			res := h.try(q, acc)
			localRelease()
			release()
			h.publishModelWindows(acc, q.model, res.kind == done)
			switch res.kind {
			case vibeLimit:
				// Explicit quota refusals did not run the turn. Allow a fresh
				// attempt for each exhausted account, even at maxAttempts=1.
				if pinned == nil && q.at.vibeLimits < h.Pool.Len() {
					q.at.vibeLimits++
					attempt--
				}
			case done:
				return
			case retrySame:
				delete(q.at.tried, acc.UID)
				forced = acc
				continue
			case stop:
				h.finishError(q, acc, res)
				return
			case prepareFailed:
				h.finishPrepareError(q, acc, res.prepareErr)
				return
			case abort:
				aborted = true
			}
			if aborted {
				break
			}
		}
		if !aborted && pinned == nil && q.realm == realm.MistralVibe && q.at.kind == failNone && h.allVibeSpent(q) {
			if h.useStudio(q, key) {
				forced = nil
				continue
			}
			q.at.last429, q.at.last429Detail = true, "Vibe allowance exhausted; no eligible Studio fallback"
			h.fail(q)
			return
		}
		// This model is used up on every account that could serve it: try the
		// next model of the configured chain before giving up.
		if !aborted && !q.vibeFallback && h.advanceModelChain(q) {
			forced = nil
			continue
		}
		// The free model was used up on every account: move to its paid sibling
		// and run the whole selection again (legacy open_upstream recursion).
		if !aborted && !fallbackTried && h.fallbackToPaidModel(q) {
			fallbackTried = true
			forced = nil
			continue
		}
		h.fail(q)
		return
	}
}

func minDur(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func unionExclude(a, b map[string]struct{}) map[string]struct{} {
	out := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		out[k] = struct{}{}
	}
	for k := range b {
		out[k] = struct{}{}
	}
	return out
}

// betterAccount prefers the lowest feedback-adjusted score; if scores tie, it
// keeps the earlier candidate (the most recent warm account).
func (h *Handler) betterAccount(a, b *pool.Account) bool {
	if a == nil || b == nil {
		return a != nil
	}
	return h.AccountScore(a, "") < h.AccountScore(b, "")
}

// AccountScore is the scheduler's feedback rank: lower is better. It combines
// slot pressure, recent TTFT/error feedback and the manual weight. The load
// term is normalised by the per-account cap when one is configured, so a
// 4-slot account at 2/4 is not treated as better than a 32-slot account at 2/32.
func (h *Handler) AccountScore(a *pool.Account, _ string) int64 {
	if a == nil {
		return int64(^uint64(0) >> 1)
	}
	load := int64(a.Inflight()) * 1000
	if max := a.MaxInflight(); max > 0 {
		load = int64(a.Inflight()) * 10_000 / int64(max)
	}
	score := load
	if h != nil && h.Sched != nil {
		if ttft, errRate, ok := h.Sched.Score(a.UID); ok {
			if ttft > 0 {
				score += int64(ttft * 10)
			}
			if errRate > 1 {
				errRate = 1
			}
			if errRate > 0 {
				score += int64(errRate * 100_000)
			}
		}
	}
	if w := a.Weight(); w > 1 {
		score -= int64(w) * 500
	}
	return score
}

func (h *Handler) finishPrepareError(q *request, acc *pool.Account, err error) {
	trace := &debuglog.FailureTrace{ErrorOrigin: "local", Stage: "prepare_outbound", LocalCode: "invalid_request_error"}
	if q.openDesign {
		trace.Stage = "prepare_opendesign"
	}
	msg := "local request preparation failed"
	var param *custom.ParameterError
	switch {
	case errors.As(err, &trace.Budget):
		trace.LocalCode = "context_length_exceeded"
		msg = trace.Budget.Error()
	case errors.As(err, &param):
		msg = param.Error()
	}
	if q.debug != nil {
		q.debug.entry.FailureTrace = trace
		q.debug.setFinalError(http.StatusBadRequest, msg)
	}
	h.emitWithLatency(q.r.Context(), UsageEvent{
		At: q.start, Model: q.model, Account: acc.UID, KeyID: q.keyID, Stream: q.stream,
		Outcome: "failed", Status: http.StatusBadRequest, Elapsed: time.Since(q.start),
		RequestID: q.requestID, Failure: trace, LocalDiagnostic: msg,
	})
	if q.anth {
		writeAnthropicCodedError(q.w, http.StatusBadRequest, msg, trace.LocalCode)
		return
	}
	writeCodedError(q.w, http.StatusBadRequest, msg, "invalid_request_error", q.requestID, "", trace.LocalCode)
}

// finishError relays an upstream error that must not be retried elsewhere.
func (h *Handler) finishError(q *request, acc *pool.Account, res result) {
	// Mask credentials before the body is turned into client-facing text: an
	// upstream answer that quotes the rejected token would otherwise hand it out.
	body := redactBody(res.body, acc.Record())
	detail := publicUpstreamDetail(res.status, body)
	typ := "server_error"
	if res.status == http.StatusBadRequest || res.status == http.StatusForbidden || res.status == http.StatusRequestEntityTooLarge || res.status == http.StatusUnprocessableEntity {
		typ = "invalid_request_error"
	}
	code := upstreamCodeOf(body)
	msg := withUpstreamCode(fmt.Sprintf("upstream %d: %s", res.status, detail), code)
	diagnostic := ""
	if q.openDesign && (res.status == http.StatusBadRequest || res.status == http.StatusUnprocessableEntity) {
		code, diagnostic = openDesignErrorFields(body)
		msg = withUpstreamCode(fmt.Sprintf("upstream %d: %s", res.status, detail), code)
		if diagnostic != "" {
			msg += "; " + diagnostic
		}
	}
	if realm.IsCodeArts(acc.Realm) && res.status == http.StatusBadRequest {
		if fault := codearts.ParseChatError(body); fault != nil && fault.Code == codearts.ModelArtsInvalidRequestCode {
			code, diagnostic = fault.Code, fault.Diagnostic
			msg = diagnostic
			if msg == "" {
				msg = withUpstreamCode("upstream 400: invalid request parameters", code)
			}
		}
	}
	q.upstreamCode = code
	var failure *debuglog.FailureTrace
	if res.providerResponse {
		failure = &debuglog.FailureTrace{ErrorOrigin: "provider", Stage: "upstream_response"}
		if q.debug != nil {
			q.debug.entry.FailureTrace = failure
		}
	}
	h.emitWithLatency(q.r.Context(), UsageEvent{At: q.start, Model: q.model, Account: acc.UID, KeyID: q.keyID, Stream: q.stream,
		Outcome: "failed", Status: res.status, Elapsed: time.Since(q.start),
		UpstreamCode: code, UpstreamDiagnostic: diagnostic, RequestID: q.requestID, Shape: q.shape, Failure: failure})
	q.httpErr(res.status, msg, typ)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

type resultKind int

const (
	done          resultKind = iota // response fully handled
	retry                           // try another account
	retrySame                       // try the same account again (token refreshed / prompt degraded)
	stop                            // hand this upstream error to the client, no more attempts
	abort                           // give up and report from the recorded failure state
	prepareFailed                   // locally rejected before upstream dispatch
	vibeLimit                       // ACP refused before starting this turn
)

type result struct {
	kind             resultKind
	status           int
	body             []byte
	prepareErr       error
	providerResponse bool
}

func (h *Handler) chatURL(acc *pool.Account, product string) string {
	if acc.Realm == realm.MistralVibe {
		return "vibe://local/v1/messages"
	}
	if h.UpstreamOverride != "" {
		return strings.TrimRight(h.UpstreamOverride, "/") + chatPathFor(acc.Realm)
	}
	if realm.IsCustom(acc.Realm) {
		return h.customChatURL(acc.Record())
	}
	base, _ := identity.Endpoint(acc.Realm, product)
	return base + chatPathFor(acc.Realm)
}

func egressKey(rawURL, proxy string) string {
	host := rawURL
	if u, err := url.Parse(rawURL); err == nil {
		host = u.Scheme + "://" + u.Host
	}
	return host + "|" + proxy
}

// try performs one upstream attempt with acc.
func (h *Handler) try(q *request, acc *pool.Account) (res result) {
	rec := acc.Record()
	if meta := metaFrom(q.r.Context()); meta != nil {
		meta.mistral = mistralRoute(q, rec)
	}
	if acc.Realm == realm.MistralVibe && len(q.vibeMessages) > 0 {
		return h.vibeNative(q, acc)
	}
	if realm.IsRaccoon(rec.Realm) && !raccoon.AllowsModel(rec, q.model) {
		// Discovery can change after selection. This attempt never reached the
		// upstream, so continue with another compatible account.
		return result{kind: retry}
	}
	if realm.IsMistral(rec.Realm) && !mistral.RecordAllowsModel(rec, q.model) {
		// Same rule: a model one key cannot call is not a failure of the turn.
		return result{kind: retry}
	}
	isCodeArts := realm.IsCodeArts(rec.Realm)
	if isCodeArts {
		startCodeArtsAttempt(q.r.Context(), acc.UID)
	}
	product := identity.NormalizeProduct(rec.Product)
	out := h.buildOutbound(q, rec, product)
	if out.err != nil {
		return result{kind: prepareFailed, status: http.StatusBadRequest, prepareErr: out.err}
	}

	if isCodeArts {
		if blocked, reason := h.sizeGate.blocked(acc.UID, len(out.body), time.Now()); blocked {
			h.logger().Warn("codearts request exceeds a measured size wall; failing over",
				"account", short(acc.UID), "bytes", len(out.body), "wall", reason)
			h.noteAccountFull(q, acc)
			noteCodeArtsOutcome(q.r.Context(), "request_size")
			q.at.skipped++
			return result{kind: retry}
		}
	}
	q.attemptBytes = len(out.body)
	q.toolNames = out.names
	if isCodeArts {
		q.shape = requestShapeOf(q.payload, out)
		setRequestShape(q.r.Context(), q.shape)
		if meta := metaFrom(q.r.Context()); meta != nil {
			meta.codeArtsModel = q.model
		}
	}

	ctx, cancel := context.WithCancel(q.r.Context())
	defer cancel()
	var firstOutput *time.Timer
	// This timer covers registration, upload, headers and the first event.
	// Stop it at commitment so it cannot interrupt a healthy long stream.
	if isCodeArts {
		if q.codeArtsAttempt == 0 {
			q.codeArtsAttempt = codeArtsWaitBudget(q.payload).attempt
		}
		wait := q.codeArtsAttempt
		if !q.codeArtsDeadline.IsZero() {
			wait = minDur(wait, time.Until(q.codeArtsDeadline))
		}
		if wait <= 0 {
			return result{kind: stop, status: http.StatusGatewayTimeout, body: publicRequestError(errFirstOutputTimeout.Error())}
		}
		firstOutput = time.AfterFunc(wait, cancel)
		defer firstOutput.Stop()
	}
	// The Huawei channel gates each account to three upstream conversations:
	// register the lease first so a full account fails over instead of earning
	// a TM.00001041 from the upstream.
	sessionID := ""
	if isCodeArts && h.Sessions != nil {
		leaseStart := time.Now()
		sess, serr := h.Sessions.Begin(ctx, acc)
		noteCodeArtsPhase(q.r.Context(), "lease", time.Since(leaseStart))
		switch {
		case serr == nil:
			defer sess.Close()
			sessionID = sess.ID()
		case errors.Is(serr, codeartsync.ErrSessionsFull):
			// The account already holds its three leases: let the picker choose
			// another one instead of earning a TM.00001041.
			h.noteAccountFull(q, acc)
			noteCodeArtsOutcome(q.r.Context(), "session_full")
			q.at.skipped++
			return result{kind: retry}
		default:
			var upstreamErr *codearts.HeartbeatError
			if errors.As(serr, &upstreamErr) {
				return h.classify(q, acc, upstreamErr.Status, upstreamErr.Body, "", rec)
			}
			if q.r.Context().Err() != nil {
				return result{kind: done}
			}
			q.at.kind, q.at.lastErr = failTransport, serr
			noteCodeArtsOutcome(q.r.Context(), "lease_failed")
			return result{kind: retry}
		}
	}

	hdrs := h.chatHeaders(q, rec, product, out, sessionID)
	cfg := h.Settings.UpstreamConfig()

	if q.sessionKey != "" {
		_, q.affinityObservation = h.Pool.Affinity().ObserveContext(q.r.Context(), q.sessionKey)
	}
	tDo := time.Now()
	beginAttempt(q.r.Context())
	target := h.chatURL(acc, product)
	if realm.IsMistral(rec.Realm) {
		h.Up.SetStandardH2Shards(cfg.EffectiveMistralH2Shards())
	}
	wire := h.Up.Wire(acc.UID, acc.Proxy())
	if realm.IsGoogleAIPlan(rec.Realm) {
		// OpenCode v2.5.1 runs Bun fetch, which defaults to HTTP/1.1.
		wire.SetStandardH2Shards(0)
	}
	wireReq := upstream.Request{
		Method: http.MethodPost, URL: target, Headers: hdrs,
		Body: out.body, HeaderTimeout: cfg.HeaderTimeout,
		FreshConnection: isCodeArts || realm.IsRaccoon(rec.Realm),
		StandardHTTP:    realm.IsMistral(rec.Realm) || realm.IsGoogleAIPlan(rec.Realm),
	}
	if realm.IsGoogleAIPlan(rec.Realm) {
		wireReq.HeaderTimeout = googleai.StreamTimeout
	}
	if isCodeArts {
		// The pre-output timer is the CodeArts header cap as well. Its longer
		// limits are needed when the upstream sends headers with its first data.
		wireReq.HeaderTimeout = q.codeArtsAttempt
		wireReq.OnPhase = func(phase string, elapsed time.Duration) {
			noteCodeArtsPhase(q.r.Context(), phase, elapsed)
		}
	}
	dbgAttempt := q.debug.beginAttempt(acc, rec, product, target, hdrs, out)
	if out.singleAttempt {
		// Transport and first-output failures may normally rotate accounts.
		// Once dispatched, never replay this unverified near-limit payload.
		defer func() {
			if res.kind == retry || res.kind == retrySame {
				res.kind = abort
			}
		}()
	}
	resp, err := dispatchChat(ctx, acc, q, wire, wireReq)
	if traceTimings {
		h.logger().Info("trace", "pre_ms", tDo.Sub(q.start).Milliseconds(), "upstream_headers_ms", time.Since(tDo).Milliseconds())
	}
	if err != nil {
		dbgAttempt.setTransportError(err)
		if q.r.Context().Err() != nil {
			return result{kind: done}
		}
		if isCodeArts {
			if ctx.Err() != nil && upstream.IsAmbiguousRequest(err) {
				noteCodeArtsOutcome(q.r.Context(), "headers_timeout")
				return result{kind: stop, status: http.StatusGatewayTimeout, body: publicRequestError(errFirstOutputTimeout.Error())}
			}
			noteCodeArtsOutcome(q.r.Context(), "transport")
		}
		return h.transportError(q, acc, err, egressKey(target, acc.Proxy()))
	}
	defer resp.Body.Close()
	body := io.Reader(resp.Body)
	if isCodeArts {
		body = codeArtsReplyBody(body, resp.Header.Get("Content-Encoding"))
	} else if realm.IsGoogleAIPlan(rec.Realm) {
		decoded, decodeErr := googleai.DecodeBody(resp.Body, resp.Header.Get("Content-Encoding"))
		if decodeErr != nil {
			return result{kind: stop, status: http.StatusBadGateway, body: publicRequestError(decodeErr.Error())}
		}
		if resp.StatusCode == http.StatusOK {
			decoded = continueGoogleAIStream(ctx, wire, target, hdrs, out.body, decoded)
		}
		defer decoded.Close()
		body = decoded
	}

	if resp.StatusCode != http.StatusOK {
		eb := readUpstreamErrorBody(body, cancel, 2*time.Second)
		dbgAttempt.setErrorResponse(resp.StatusCode, resp.Header, eb)
		q.lastRetryAfter = resp.Header.Get("Retry-After")
		if h.vibeRefused(q, acc, resp) {
			return result{kind: vibeLimit}
		}
		if acc.Realm == realm.MistralVibe && (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity || resp.Header.Get("X-Should-Retry") == "false") {
			for _, name := range []string{"X-Should-Retry", "Retry-After", "X-Magpie-Sign-In"} {
				if v := resp.Header.Get(name); v != "" {
					q.w.Header().Set(name, v)
				}
			}
			return result{kind: stop, status: resp.StatusCode, body: eb, providerResponse: true}
		}
		res := h.classify(q, acc, resp.StatusCode, eb, egressKey(target, acc.Proxy()), rec)
		q.lastRetryAfter = ""
		if out.singleAttempt {
			res = result{kind: stop, status: resp.StatusCode, body: eb}
		}
		res.providerResponse = true
		return res
	}
	var dbgTap *debugResponseTap
	if dbgAttempt != nil {
		dbgTap, body = dbgAttempt.tapResponse(resp.StatusCode, resp.Header, body)
		defer dbgTap.finish()
	}
	idle := cfg.IdleTimeout
	if realm.IsGoogleAIPlan(rec.Realm) {
		idle = googleai.StreamTimeout
	}
	if isCodeArts {
		staged, serr := h.stageCodeArtsOutput(q, body)
		if serr != nil || !firstOutput.Stop() {
			if q.r.Context().Err() != nil {
				return result{kind: done}
			}
			var fault *codearts.ChatError
			if errors.As(serr, &fault) {
				return h.classify(q, acc, fault.Status, fault.Body, egressKey(target, acc.Proxy()), rec)
			}
			// The completed upload may have been processed. An empty or timed
			// out read does not prove that repeating the turn is safe.
			status := http.StatusBadGateway
			if ctx.Err() != nil || serr == nil {
				serr, status = errFirstOutputTimeout, http.StatusGatewayTimeout
			}
			noteCodeArtsOutcome(q.r.Context(), "first_output_failed")
			return result{kind: stop, status: status, body: publicRequestError(serr.Error())}
		}
		body = staged
		noteCodeArtsOutcome(q.r.Context(), "accepted")
	} else if realm.IsGoogleAIPlan(rec.Realm) {
		body = googleai.NewStreamAdapter(body, q.viewModel())
	} else {
		body = deepSeekReasoningBody(q, customResponseBody(q, body))
		// Mistral's SSE carries typed content arrays and an undocumented "p"
		// padding field on every frame; both break a strict OpenAI client.
		// Chat Completions (q.sink == nil) normalizes these inline inside
		// pipeStream/collect to avoid an extra 64 KiB reader and JSON pass;
		// alternate sinks (Anthropic /v1/messages, OpenAI /v1/responses) keep
		// the stream adapter.
		if q.sink != nil {
			body = mistralStreamBody(q, body)
		}
	}
	acc.NoteResult(true)
	if lifted := acc.NoteSuccess(q.model); lifted != nil {
		h.persistRecord(lifted)
	}
	if h.Settings.EgressBackoff() {
		h.egress.success(egressKey(target, acc.Proxy()))
	}
	h.resetSwitch(acc.UID, q.model)
	if q.stream && !isCodeArts {
		staged, serr := h.stageFirstOutput(q, body, cancel)
		if serr != nil {
			if q.r.Context().Err() != nil {
				return result{kind: done}
			}
			return h.firstOutputFailure(q, acc, serr)
		}
		body = staged
	}
	if q.sessionKey != "" {
		h.Pool.Affinity().BindObserved(q.sessionKey, acc.UID, q.affinityObservation)
	}
	if meta := metaFrom(q.r.Context()); meta != nil {
		meta.removedPromptTokens = out.removedPromptTokens
	}
	if q.sink != nil {
		q.codeArtsSessionID = sessionID
		q.sink(q, acc, cancel, idle, body)
	} else if q.stream {
		if isCodeArts || q.openDesign || realm.IsGoogleAIPlan(rec.Realm) {
			h.pipeStream(q.w, q.r, cancel, idle, body, acc, q.viewModel(), q.keyID, q.effort(h), q.start, q.maxTPS, q.toolNames, q.shape, codearts.IncludeUsage(q.payload))
		} else {
			h.pipeStream(q.w, q.r, cancel, idle, body, acc, q.viewModel(), q.keyID, q.effort(h), q.start, q.maxTPS, q.toolNames, q.shape)
		}
	} else {
		h.aggregate(q.w, q.r, cancel, idle, body, acc, q.viewModel(), q.keyID, q.effort(h), q.start, q.toolNames)
	}
	return result{kind: done}
}

// persistRecord stores a changed account record (best effort: a failed write
// only costs the state across a restart).
func (h *Handler) persistRecord(rec *accounts.Record) {
	if h.Persist == nil || rec == nil {
		return
	}
	if err := h.Persist(rec); err != nil {
		h.logger().Warn("account record not persisted", "account", short(rec.UID), "err", err)
	}
}

// outbound is one attempt's wire body. gz only matters for the WorkBuddy
// channels: a CodeArts request signs the payload hash, so its body is never
// compressed and the hash is computed over exactly what is sent.
type outbound struct {
	body  []byte
	plain []byte // uncompressed JSON when body is gzipped (for debug capture)
	gz    bool
	// names restores the tool names shortened for the Huawei channel.
	names               *codearts.ToolNameMap
	maxTokens           int64
	removedPromptTokens int
	singleAttempt       bool
	err                 error
}

// chatPathFor returns the chat endpoint of an upstream channel.
func chatPathFor(r string) string {
	if realm.IsCodeArts(r) {
		return codearts.ChatPath
	}
	if realm.IsRaccoon(r) {
		return raccoon.ChatPath
	}
	if realm.IsMistral(r) || realm.IsCustom(r) {
		return mistral.ChatPath
	}
	if realm.IsGoogleAIPlan(r) {
		return googleai.InteractionsPath
	}
	return ChatPath
}

func historyLimitBytes(mib float64) int {
	if mib <= 0 {
		return 0
	}
	return max(1, int(mib*(1<<20)))
}

// buildOutbound renders the body of one attempt for the account's channel.
func (h *Handler) buildOutbound(q *request, rec *accounts.Record, product string) outbound {
	if rec.Realm == realm.MistralVibe {
		body, err := vibeBody(q)
		return outbound{body: body, err: err}
	}
	if q.historyChannel != rec.Realm && h.Settings != nil {
		mib, tokens, enabled := h.Settings.HistoryLimits(rec.Realm)
		q.historyChannel = rec.Realm
		q.historyLimits = chathistory.Limits{Bytes: historyLimitBytes(mib), Tokens: tokens}
		q.historyReport = enabled
	}
	out := h.buildLimitedOutbound(q, rec, product, q.historyLimits)
	if !q.historyReport {
		out.removedPromptTokens = 0
	}
	return out
}

func dispatchChat(ctx context.Context, acc *pool.Account, q *request, wire *upstream.Wire, req upstream.Request) (*http.Response, error) {
	if acc.Realm != realm.MistralVibe {
		return wire.Do(ctx, req)
	}
	if acc.Proxy() != "" {
		return nil, fmt.Errorf("per-account proxy is not supported by the Mistral Vibe host")
	}
	return mistralvibe.Call(ctx, "chat", acc.Record().AccessToken, req.Body, q.r.Header)
}

func (h *Handler) buildLimitedOutbound(q *request, rec *accounts.Record, product string, limits chathistory.Limits) outbound {
	q.openDesign = false
	q.arrayTools = nil
	if realm.IsCustom(rec.Realm) {
		if strings.TrimSpace(q.model) == "" {
			return outbound{err: fmt.Errorf("model is required on custom channel %s", rec.Realm)}
		}
		maxImages := 0
		payload := h.channelPayload(q, rec.Realm)
		if ch, ok := h.customChannel(rec.Realm); ok {
			maxImages = ch.MaxImagesFor(q.model)
			if ch.PlatformType == custom.PlatformOpenDesign {
				q.openDesign = true
				var budget custom.Model
				for _, m := range ch.Models {
					if strings.EqualFold(q.model, m.ID) {
						budget.ContextWindow, budget.InputBudget, budget.MaxOutput = m.ContextWindow, m.InputBudget, m.MaxOutput
						break
					}
				}
				body, admission, err := custom.PrepareOpenDesign(payload, q.model, maxImages, limits, budget)
				q.arrayTools = admission.ArrayTools
				return outbound{body: body, removedPromptTokens: admission.RemovedTokens, singleAttempt: admission.SingleAttempt, err: err}
			}
		}
		body, removed, err := custom.PrepareLimited(payload, q.model, maxImages, limits)
		if err != nil {
			return outbound{err: err}
		}
		return outbound{body: body, removedPromptTokens: removed}
	}
	if realm.IsGoogleAIPlan(rec.Realm) {
		payload := h.channelPayload(q, rec.Realm)
		body, removedPromptTokens, err := googleai.PrepareBody(payload, q.model, limits)
		if err != nil {
			return outbound{err: err}
		}
		return outbound{body: body, removedPromptTokens: removedPromptTokens}
	}
	if realm.IsMistral(rec.Realm) {
		// Mistral is a plain OpenAI endpoint: no WorkBuddy shaping, no gzip.
		// Per-channel prompt rules / sanitization (off by default) run before
		// Mistral's model-specific thinking/history preparation.
		wireModel := mistral.WireName(q.model)
		if wireModel == "" {
			return outbound{err: fmt.Errorf("model is required on the mistral channel")}
		}
		if !mistral.RecordAllowsModel(rec, q.model) {
			return outbound{err: fmt.Errorf("model %q is not available on the mistral channel", q.model)}
		}
		activeScope := pool.MistralScope(rec)
		if s := mistral.ScopeName(q.mistralScope); s != "" {
			activeScope = s
		}
		cacheKey := wireModel + "\x00" + activeScope
		if q.mistralOut != nil {
			if cached, ok := q.mistralOut[cacheKey]; ok {
				return cached
			}
		}
		basePayload := h.channelPayload(q, rec.Realm)
		if basePayload == nil {
			return outbound{err: mistral.ErrEmptyBody}
		}
		payload := basePayload.Clone()
		if h.Catalog != nil && !payload.Has("max_tokens") && !payload.Has("max_completion_tokens") {
			if n := h.Catalog.MaxOutputTokens(wireModel); n > 0 {
				payload.Set("max_tokens", n)
			}
		}
		// Which allowance this call draws from is decided by the body, not by the
		// transport: measured 2026-11-30, a chat call carrying no "metadata"
		// block is billed from the $30 Studio allowance (and answers 402 once
		// that is spent, even with the $300 Vibe allowance untouched), while the
		// same call with the official client's metadata block draws from Vibe.
		// Route according to the active scope on a clone so switching scopes on
		// retry never leaves stale metadata on q.payload.
		payload.Set("model", wireModel)
		if activeScope != mistral.ScopeStudio {
			payload = mistral.StampMetadata(payload, q.sessionKey, q.turnID)
		} else {
			payload.Delete(mistral.MetadataKey)
		}
		body, removedPromptTokens, err := mistral.PrepareBodyOwned(payload, wireModel, limits)
		if err != nil {
			return outbound{err: err}
		}
		res := outbound{body: body, removedPromptTokens: removedPromptTokens}
		if q.mistralOut == nil {
			q.mistralOut = make(map[string]outbound, 2)
		}
		q.mistralOut[cacheKey] = res
		return res
	}
	if realm.IsRaccoon(rec.Realm) {
		wireModel, ok := raccoon.ResolveChatModel(rec, q.model)
		if !ok {
			return outbound{err: fmt.Errorf("model %q is not available on the raccoon channel", q.model)}
		}
		var budget raccoon.BudgetPolicy
		if h.Settings != nil {
			up := h.Settings.UpstreamConfig()
			budget = raccoon.BudgetPolicy{
				MinMaxTokens:     up.RaccoonDeepSeekMinMaxTokens,
				DefaultLowEffort: up.RaccoonDeepSeekDefaultLowEffort,
			}
		}
		payload := h.channelPayload(q, rec.Realm)
		body, removedPromptTokens, err := raccoon.PrepareLimited(payload, wireModel, limits, budget)
		if err != nil {
			return outbound{err: err}
		}
		return outbound{body: body, removedPromptTokens: removedPromptTokens}
	}
	if realm.IsCodeArts(rec.Realm) {
		wire := codearts.WireName(rec, q.model)
		payload := h.channelPayload(q, rec.Realm)
		if h.Catalog != nil && !payload.Has("max_tokens") && !payload.Has("max_completion_tokens") {
			n := h.Catalog.MaxOutputTokens(wire)
			if n == 0 && wire != q.model {
				n = h.Catalog.MaxOutputTokens(q.model)
			}
			if n > 0 {
				payload = payload.Clone()
				payload.Set("max_tokens", n)
			}
		}
		body, names, maxTokens, removedPromptTokens, err := codearts.PrepareLimited(payload, wire, identity.ConversationIDFor(rec.UID, q.sessionKey), limits)
		if err != nil {
			return outbound{err: err}
		}
		return outbound{body: body, names: names, maxTokens: maxTokens, removedPromptTokens: removedPromptTokens}
	}
	enc, gz, err := q.bodyFor(product, limits)
	if err != nil {
		return outbound{err: err}
	}
	return outbound{body: enc.wire(gz), plain: enc.plain, gz: gz, removedPromptTokens: enc.removed}
}

// chatHeaders builds the outbound headers of one attempt for the account's
// identity: the conversation id is stable per (account, session key), the turn
// request id is shared by every retry of one user turn.
func (h *Handler) chatHeaders(q *request, rec *accounts.Record, product string, out outbound, sessionID string) identity.Headers {
	if realm.IsCustom(rec.Realm) {
		requestID := q.turnID
		if requestID == "" {
			requestID = custom.RequestID()
		}
		var overrides map[string]string
		if ch, ok := h.customChannel(rec.Realm); ok {
			overrides = ch.Headers
		}
		return custom.ChatHeaders(custom.KeyOf(rec), requestID, overrides)
	}
	if realm.IsGoogleAIPlan(rec.Realm) {
		return googleai.ChatHeaders(rec.AccessToken)
	}
	if realm.IsMistral(rec.Realm) {
		// Prompt caching is per conversation: forwarding the affinity id keeps a
		// chat's prefix cacheable while it stays on one key.
		requestID := q.turnID
		if requestID == "" {
			requestID = mistral.RequestID()
		}
		hdrs := mistral.ChatHeaders(mistral.CredentialOf(rec).Key, requestID)
		if q.sessionKey != "" {
			hdrs.Set(mistral.SessionHeader, q.sessionKey)
		}
		return hdrs
	}
	if realm.IsRaccoon(rec.Realm) {
		return raccoon.ChatHeaders(raccoon.CredentialOf(rec), raccoon.RequestID())
	}
	if realm.IsCodeArts(rec.Realm) {
		return codearts.ChatHeaders(codearts.CredentialOf(rec), rec.AccessToken, q.turnID, "", sessionID, codearts.WireName(rec, q.model),
			codearts.IsBenefitModel(rec, q.model), out.body)
	}
	conv := ""
	if product == identity.ProductVSCode {
		conv = q.vscodeConv
	} else if q.sessionKey != "" {
		conv = identity.ConversationIDFor(rec.UID, q.sessionKey)
	}
	hdrs := identity.ChatHeaders(identity.ChatParams{
		Params: identity.Params{
			Product: product, Realm: rec.Realm, UID: rec.UID, Token: rec.AccessToken,
			ConversationID: conv, EnterpriseID: rec.EnterpriseID, TenantID: rec.EnterpriseID,
			Model: q.model, SessionKey: q.sessionKey, TurnRequestID: q.turnID,
		},
		DeviceToken: h.Settings.ResolveDeviceToken(),
	})
	if out.gz {
		hdrs.Set("Content-Encoding", identity.RequestContentEnc)
	}
	return hdrs
}

func (h *Handler) firstOutputFailure(q *request, acc *pool.Account, err error) result {
	acc.NoteResult(false)
	q.at.kind = failTransport
	q.at.lastErr = err
	q.charge(acc, "first output: "+truncate(err.Error(), 120), true)
	cool := 60 * time.Second
	if h.Pool.RealmLen(q.realm) <= 1 {
		cool = 3 * time.Second
	}
	acc.CoolDown(time.Now().Add(cool))
	h.logger().Warn("upstream produced no usable first output", "account", short(acc.UID), "err", err, "cooling", cool)
	return result{kind: retry}
}

// maxTimeoutRetries caps how many retries a single request performs after
// upstream timeouts (e.g. HeaderTimeout / context.DeadlineExceeded) so repeated
// 120s timeouts cannot stack unboundedly before returning a plain 502 to
// downstream gateways for backup-channel failover.
const maxTimeoutRetries = 1

// transportError files a failure that produced no HTTP status.
func (h *Handler) transportError(q *request, acc *pool.Account, err error, egKey string) result {
	acc.NoteResult(false)
	q.at.lastErr, q.at.lastStatus, q.at.lastBody = err, 0, nil
	q.demote(h, acc)
	now := time.Now()
	switch {
	case isTLSVerify(err):
		// one attempt is enough: the chain is the same for every account
		q.at.kind = failTLS
		return result{kind: abort}
	case isLocalNetwork(err):
		// the machine has no network: no byte left it, so nobody is charged
		q.at.kind = failLocalNet
		q.at.netHits++
		if q.at.netHits == 1 {
			h.logger().Warn("local network looks down; not charging any account", "err", err)
		}
		if !sleepCtx(q.r.Context(), minDur(time.Duration(300*q.at.netHits)*time.Millisecond, 1500*time.Millisecond)) {
			return result{kind: done}
		}
		return result{kind: retry}
	case isTransient(err):
		q.at.kind = failTransport
		q.at.transient++
		if isTimeoutErr(err) {
			q.at.timeouts++
			if q.at.timeouts > maxTimeoutRetries {
				h.logger().Warn("upstream request timed out repeatedly; returning 502",
					"account", short(acc.UID), "timeouts", q.at.timeouts, "err", err)
				return result{kind: abort}
			}
		}
		if h.Settings.EgressBackoff() {
			// a transport blip is the path's problem, not the account's
			wait := h.egress.note(egKey, now)
			h.logger().Warn("upstream connection hiccup, backing off the egress", "account", short(acc.UID), "err", err, "backoff", wait.Round(time.Millisecond))
			if !sleepCtx(q.r.Context(), minDur(wait, egressSleepMax)) {
				return result{kind: done}
			}
			return result{kind: retry}
		}
		q.charge(acc, "connection: "+truncate(err.Error(), 120), true)
		_, _, fails, degrade := acc.Streaks()
		h.logger().Warn("upstream connection hiccup, retrying", "account", short(acc.UID), "err", err, "fails", fails, "degrade", degrade)
		if !sleepCtx(q.r.Context(), minDur(time.Duration(600*q.at.transient)*time.Millisecond, 2*time.Second)) {
			return result{kind: done}
		}
		return result{kind: retry}
	}
	q.at.kind = failTransport
	q.charge(acc, truncate(err.Error(), 120), true)
	cool := 60 * time.Second
	if h.Pool.RealmLen(q.realm) <= 1 {
		cool = 3 * time.Second
	}
	acc.CoolDown(now.Add(cool))
	h.logger().Warn("upstream request failed", "account", short(acc.UID), "err", err, "cooling", cool)
	return result{kind: retry}
}

func short(uid string) string {
	if len(uid) > 8 {
		return uid[:8]
	}
	return uid
}

// classify decides what an upstream HTTP error means for scheduling.
func (h *Handler) classify(q *request, acc *pool.Account, status int, body []byte, egKey string, observed *accounts.Record) result {
	acc.NoteResult(false)
	now := time.Now()
	q.at.kind, q.at.lastStatus, q.at.lastBody, q.at.lastErr = failHTTP, status, body, nil
	if realm.IsRaccoon(acc.Realm) {
		if res, handled := h.classifyRaccoon(q, acc, status, body, observed, now); handled {
			return res
		}
	}
	if realm.IsGoogleAIPlan(acc.Realm) {
		if res, handled := h.classifyGoogleAI(q, acc, status, q.lastRetryAfter, body, observed, now); handled {
			return res
		}
	}
	if realm.IsMistral(acc.Realm) {
		if res, handled := h.classifyMistral(q, acc, status, body, observed, now); handled {
			return res
		}
	}
	if realm.IsCustom(acc.Realm) {
		if res, handled := h.classifyCustom(q, acc, status, body, observed, now); handled {
			return res
		}
	}
	if realm.IsCodeArts(acc.Realm) {
		if fault := codearts.ParseChatError(body); fault != nil && fault.Status == http.StatusPaymentRequired {
			status = fault.Status
			q.at.lastStatus = status
		}
		code := upstreamCodeOf(body)
		if code == "" {
			code = strconv.Itoa(status)
		}
		noteCodeArtsOutcome(q.r.Context(), code)
		// A too-large body comes back as 413 (API gateway) or 001001005 (the
		// inference backend); remember the measured wall so the same size does
		// not burn another round trip.
		if status == http.StatusRequestEntityTooLarge || (codearts.IsFatalRequestError(body) && q.attemptBytes >= sizeGateMinBytes) {
			h.sizeGate.record(acc.UID, q.attemptBytes, now, fmt.Sprintf("HTTP %d: %s", status, truncate(string(body), 120)))
		}
		// A rejected request body is the client's problem: no account rotation
		// and no cooldown, or one malformed call would park the whole channel.
		if status == http.StatusRequestEntityTooLarge || codearts.IsFatalRequestError(body) {
			if status != http.StatusRequestEntityTooLarge {
				status = http.StatusBadRequest
			}
			return result{kind: stop, status: status, body: body}
		}
		if codearts.IsSessionLimitError(body) {
			h.noteAccountFull(q, acc)
			return result{kind: retry, status: status, body: body}
		}
		// A model the account is not registered for (or a benefit model that
		// was never claimed) is an account-capability fact: park the model on
		// this account, keep rotating instead of cooling the account.
		if codearts.IsModelAccessError(body) || code == "TM.00001051" {
			if rec, isNew := acc.NoteModelError(q.model, time.Time{}, 30*time.Minute, "codearts model access", truncate(string(body), 200), now); isNew && rec != nil {
				h.persistRecord(rec)
			}
			q.demote(h, acc)
			return result{kind: retry, status: status, body: body}
		}
		if status == http.StatusUnauthorized || codearts.IsExpiredAccessToken(body) {
			if h.refreshCodeArtsAfterRejection(q, acc, observed) {
				return result{kind: retrySame, status: status, body: body}
			}
			acc.CoolDown(now.Add(gatewayRejectionCooldown))
			q.demote(h, acc)
			return result{kind: retry, status: status, body: body}
		}
		if status == http.StatusPaymentRequired {
			until := acc.NoteBalanceCooled("CodeArts quota exhausted", now)
			if rec := acc.MarkCreditsExhausted(now); rec != nil {
				h.persistRecord(rec)
			}
			q.demote(h, acc)
			h.logger().Warn("codearts account out of credits; parked",
				"account", short(acc.UID), "code", code, "until", until.Format(time.RFC3339))
			return result{kind: retry, status: status, body: body}
		}
		if codearts.IsGatewayRejection(body) {
			acc.CoolDown(now.Add(gatewayRejectionCooldown))
			return result{kind: retry, status: status, body: body}
		}
		if status != http.StatusTooManyRequests {
			// Generic failures cannot prove the uploaded turn was never run.
			return result{kind: stop, status: status, body: body}
		}
	}
	switch {
	case status == http.StatusTooManyRequests:
		detail := truncate(string(body), 600)
		reset, hasReset := ratelimit.ParseReset(detail)
		q.at.last429, q.at.last429Detail = true, detail
		q.demote(h, acc)
		if ratelimit.IsQuotaExhausted(detail) {
			// The credential has no quota left (429 / 14018 "额度已用尽"): that is
			// not a rate limit, so a one-minute model window would only re-burn
			// the next request. Park the whole account until the daily reset so
			// the console shows it as cooling instead of "available".
			until := acc.NoteBalanceCooled("HTTP 429 "+detail, now)
			h.logger().Warn("account out of quota (429), parked until the daily reset",
				"account", short(acc.UID), "until", until.Format(time.RFC3339))
			return result{kind: retry, status: status, body: body}
		}
		if ratelimit.IsAccountLevel(detail, hasReset) {
			wait := acc.NoteSoftRate("HTTP 429 (account soft rate)", now)
			soft, _, _, _ := acc.Streaks()
			h.logger().Warn("account soft-rate limited", "account", short(acc.UID), "scope", ratelimit.ScopePhrase(detail),
				"cooling", wait, "streak", soft)
			return result{kind: retry, status: status, body: body}
		}
		// No reset clock means nothing says whether the limit is on the credential
		// or on one model: the window goes on this model and grows on the short
		// ladder when the body is a recognised soft-limit shape.
		wait := 60 * time.Second
		var until time.Time
		if hasReset {
			until = reset
			if wait = reset.Sub(now); wait < time.Second {
				wait = time.Second
			}
		}
		if !hasReset && ratelimit.IsSoftShape(detail) {
			wait = acc.NoteUnscopedRate(now)
			h.logger().Warn("unscoped 429, parking the model", "account", short(acc.UID), "model", q.model,
				"for", wait, "streak", acc.UnscopedStreak())
		}
		if rec, isNew := acc.NoteModelError(q.model, until, wait, "HTTP 429 (model throttled)", detail, now); isNew && rec != nil {
			h.persistRecord(rec)
		}
		// Any model-scoped 429 that names a reset instant becomes a window the
		// scheduler can probe at that instant (legacy wb_window_probe).
		if hasReset && h.Windows != nil {
			h.Windows.Schedule(acc.UID, q.model, reset)
		}
		// ...and a budget sample for the remaining-usage estimate.
		if hasReset && h.Limits != nil {
			h.Limits.NoteLimit(acc.UID, q.model, acc.Record().Realm, reset, now)
		}
		if hasReset && ratelimit.IsCap(detail) {
			// only the quota-cap answer (6004) is a quota verdict worth persisting
			if rec, isNew := acc.NoteModelCap(q.model, reset, now); isNew && rec != nil {
				h.persistRecord(rec)
			}
		}
		if h.Settings.AutoSwitchProduct() && h.trySwitchProduct(acc, q.model) {
			// a new identity is a different quota line: let it be tried again
			delete(q.at.tried, acc.UID)
			acc.ClearError(q.model, true, now)
			return result{kind: retry, status: status, body: body}
		}
		h.logger().Warn("account throttled on model (429)", "account", short(acc.UID), "model", q.model, "retry_in", wait.Round(time.Second))
		return result{kind: retry, status: status, body: body}

	case status == http.StatusUnauthorized:
		q.demote(h, acc)
		// The token may simply have expired before its JWT clock did: refresh
		// once per account per request and retry that same account.
		if h.Refresher != nil && !q.refreshed[acc.UID] {
			q.refreshed[acc.UID] = true
			rctx, cancel := context.WithTimeout(q.r.Context(), 35*time.Second)
			err := h.Refresher.Refresh(rctx, acc)
			cancel()
			if err == nil {
				h.logger().Info("HTTP 401, token refreshed; retrying the same account", "account", short(acc.UID))
				return result{kind: retrySame, status: status, body: body}
			}
			h.logger().Warn("token refresh after 401 failed", "account", short(acc.UID), "err", err)
		}
		cool := 60 * time.Second
		if h.Pool.RealmLen(q.realm) <= 1 {
			cool = 3 * time.Second
		}
		acc.NoteError("HTTP 401", "")
		acc.CoolDown(now.Add(cool))
		acc.MarkTokenBad(true) // needs a refresh or a re-login before it serves again
		h.logger().Warn("account rejected (HTTP 401), rotating", "account", short(acc.UID))
		return result{kind: retry, status: status, body: body}

	case status == http.StatusPaymentRequired:
		q.demote(h, acc)
		msg := truncate(string(body), 200)
		if msg == "" {
			msg = "HTTP 402 (insufficient credits)"
		}
		acc.NoteBalanceCooled(msg, now)
		h.logger().Warn("account out of credits (402), parked until 04:00", "account", short(acc.UID))
		return result{kind: retry, status: status, body: body}

	case status == http.StatusForbidden:
		detail := truncate(string(body), 600)
		if ratelimit.IsRestriction(detail) {
			// Account-level restriction: tag the account (persisted, the picker
			// stops choosing it) and keep serving from the rest of the pool. The
			// realm-wide pause is opt-in (WB_RESTRICTION_HOLD_SECONDS), so one
			// restricted account never stops the whole gateway.
			if rec := acc.NoteRestricted(now, risk.RestrictedAccountCooldown); rec != nil {
				h.persistRecord(rec)
			}
			h.logger().Warn("account restricted by upstream (403 11140)", "account", short(acc.UID))
			q.demote(h, acc)
			q.at.last403Detail = detail
			h.guard().Note(q.realm, acc.UID)
			if q.restrictedRot >= h.guard().Cfg.RotateMax {
				return result{kind: stop, status: status, body: body}
			}
			q.restrictedRot++
			return result{kind: retry, status: status, body: body}
		}
		// Content review. In passthrough/append prompt modes a system-prompt
		// fingerprint is the usual culprit: switch to the neutral prompt until
		// 00:00 CST and retry this turn once.
		if m := h.Settings.PromptConfig().Mode; !q.degradedRetried && (m == "passthrough" || m == "append") {
			q.degradedRetried = true
			h.degrade().Trigger(now)
			h.reshape(q)
			h.logger().Info("upstream 403 (content review) -> degraded prompt retry")
			return result{kind: retrySame, status: status, body: body}
		}
		q.demote(h, acc)
		q.at.last403Detail = detail
		return result{kind: stop, status: status, body: body}

	case status >= 500:
		if code := modelScopedErrorCode(body); code != 0 && modelScopedErrorCodes[code] {
			// A dead/unsupported model must not be charged to the account: the
			// body says the model/service is unavailable, not the credential.
			if code == 11158 {
				// "model not available to this account" is per account: a paid
				// account may still serve it. Remember the refusal (24h, persisted)
				// so this account stops being picked for that model, then try the
				// next account instead of failing the whole request.
				h.logger().Warn("upstream model entitlement error; blocking model for this account",
					"account", short(acc.UID), "model", q.model, "code", code)
				if rec, changed := acc.BlockModel(q.model, now.Add(entitlementBlock), now); changed && rec != nil {
					if err := h.Persist(rec); err != nil {
						h.logger().Warn("cannot persist model entitlement block", "account", short(acc.UID), "err", err)
					}
				}
				q.demote(h, acc)
				return result{kind: retry, status: status, body: body}
			}
			// Stop rotating (another account would hit the same model error).
			h.logger().Warn("upstream model-scoped error; not charging the account",
				"account", short(acc.UID), "model", q.model, "code", code, "status", status)
			return result{kind: stop, status: status, body: body}
		}
		q.at.transient++
		q.demote(h, acc)
		if h.Settings.EgressBackoff() && (status == 502 || status == 503 || status == 504) {
			// gateway-side blips say the path is unhappy, not the credential
			wait := h.egress.note(egKey, now)
			h.logger().Warn("upstream gateway error, backing off the egress", "status", status, "model", q.model, "backoff", wait.Round(time.Millisecond))
			if !sleepCtx(q.r.Context(), minDur(wait, egressSleepMax)) {
				return result{kind: done}
			}
			return result{kind: retry, status: status, body: body}
		}
		q.charge(acc, fmt.Sprintf("HTTP %d", status), false)
		_, _, fails, _ := acc.Streaks()
		h.logger().Warn("upstream 5xx, retrying", "status", status, "model", q.model, "fails", fails)
		return result{kind: retry, status: status, body: body}
	}
	return result{kind: stop, status: status, body: body}
}

// -------------------------------------------------------- final error report

// retryAfter is the shortest wait until any account of the realm can serve model.
func (h *Handler) retryAfter(realmName, model string) int {
	now := time.Now()
	best := time.Duration(0)
	for _, a := range h.Pool.All() {
		if a.Realm != realmName || !a.Enabled() || a.Record().AccessToken == "" {
			continue
		}
		if w := a.ThrottleWait(model, now); w > 0 && (best == 0 || w < best) {
			best = w
		}
	}
	if best == 0 {
		return 60
	}
	return int(best.Seconds())
}

// realmModelThrottled: accounts exist and are healthy but all are cooling this
// model. Only a model cooldown counts: a plain account cooldown usually comes
// from a transient network error and must not read as "rate limited".
func (h *Handler) realmModelThrottled(realmName, model string) (bool, int) {
	now := time.Now()
	n := 0
	min := time.Duration(0)
	for _, a := range h.Pool.All() {
		if a.Realm != realmName || !a.Enabled() || a.Record().AccessToken == "" {
			continue
		}
		n++
		var w time.Duration
		for _, mc := range a.ModelCooldowns(now) {
			if mc.Model == model {
				w = mc.Until.Sub(now)
			}
		}
		if w <= 0 {
			return false, 0
		}
		if min == 0 || w < min {
			min = w
		}
	}
	if n == 0 {
		return false, 0
	}
	return true, int(min.Seconds())
}

func untilLocalMidnight() int {
	now := time.Now()
	next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
	s := int(next.Sub(now).Seconds())
	if s < 60 {
		s = 60
	}
	return s
}

// unavailableDetail lists why each account of a realm cannot serve (capped, so
// a huge pool does not produce a huge error).
func (h *Handler) unavailableDetail(realmName, model string) string {
	var all []*pool.Account
	for _, a := range h.Pool.All() {
		if a.Realm == realmName {
			all = append(all, a)
		}
	}
	if len(all) == 0 {
		return "；该区域没有任何账号"
	}
	now := time.Now()
	var reasons []string
	for _, a := range all {
		if r := a.UnavailableReason(model, now); r != "" {
			reasons = append(reasons, short(a.UID)+" "+r)
		}
	}
	if len(reasons) == 0 {
		return ""
	}
	sort.Strings(reasons)
	extra := ""
	if len(reasons) > 12 {
		extra = fmt.Sprintf("，…共 %d 个", len(reasons))
		reasons = reasons[:12]
	}
	return "；各账号：" + strings.Join(reasons, "，") + extra
}

// fail tells the client why no attempt succeeded, in the legacy order of
// precedence: TLS, local network, rate limit, content rejection, the last
// upstream status, a transport failure, and finally the no-account cases.
func (h *Handler) fail(q *request) {
	h.recordAdmissionWait(q)
	a := &q.at
	if realm.IsCodeArts(q.realm) && a.kind == failHTTP {
		if acc := h.Pool.Get(a.lastUID); acc != nil {
			a.lastBody = redactBody(a.lastBody, acc.Record())
		}
		q.upstreamCode = upstreamCodeOf(a.lastBody)
	}
	emit := func(status int, acc string) {
		h.emitWithLatency(q.r.Context(), UsageEvent{At: q.start, Model: q.model, Account: acc, KeyID: q.keyID, Stream: q.stream,
			Outcome: "failed", Status: status, Elapsed: time.Since(q.start),
			UpstreamCode: q.upstreamCode, RequestID: q.requestID, Shape: q.shape})
	}
	if a.lastUID != "" || a.kind != failNone || a.last429 {
		switch {
		case a.kind == failTLS:
			emit(http.StatusBadGateway, a.lastUID)
			q.httpErr(http.StatusBadGateway, "upstream TLS verification failed"+
				" (a TLS-inspecting proxy needs its CA in WB_CA_BUNDLE)", "invalid_request_error")
			return
		case a.kind == failLocalNet:
			emit(http.StatusServiceUnavailable, a.lastUID)
			q.httpErr(http.StatusServiceUnavailable, "本机网络不可用 - 请检查本机网络/代理后重试（本次不计入账号熔断）", "invalid_request_error")
			return
		case a.last429:
			emit(http.StatusTooManyRequests, a.lastUID)
			wait := h.retryAfter(q.realm, q.model)
			if q.realm == realm.MistralVibe {
				if n, err := strconv.Atoi(q.lastRetryAfter); err == nil && n > 0 {
					wait = n
				}
			}
			q.rateErr(wait, "", publicUpstreamDetail(http.StatusTooManyRequests, []byte(a.last429Detail)))
			return
		case a.last403Detail != "":
			emit(http.StatusForbidden, a.lastUID)
			q.httpErr(http.StatusForbidden, "upstream 403: "+publicUpstreamDetail(http.StatusForbidden, []byte(a.last403Detail)), "invalid_request_error")
			return
		case a.kind == failHTTP:
			emit(a.lastStatus, a.lastUID)
			q.httpErr(a.lastStatus, fmt.Sprintf("upstream %d: %s", a.lastStatus, publicUpstreamDetail(a.lastStatus, a.lastBody)), "server_error")
			return
		case a.kind == failTransport:
			emit(http.StatusBadGateway, a.lastUID)
			q.httpErr(http.StatusBadGateway, "upstream unreachable; check the gateway network or retry later", "server_error")
			return
		}
	}
	if throttled, wait := h.realmModelThrottled(q.realm, q.model); throttled {
		emit(http.StatusTooManyRequests, "")
		q.rateErr(wait, "", "usage exceeds frequency limit")
		return
	}
	if a.allFull {
		emit(http.StatusTooManyRequests, "")
		q.rateErr(1, "all accounts are at their concurrency limit; retry shortly", "concurrency_limit")
		return
	}
	if h.Guards != nil {
		if b, ok := h.Guards.AllBlocked(q.realm, q.model); ok {
			var reason string
			switch b.Kind {
			case "token":
				reason = fmt.Sprintf("every usable account reached today's token limit (%d per account); the pool resumes after local midnight", b.Limit)
			case "credit":
				reason = fmt.Sprintf("every usable account reached today's credit limit (%d per account); paid models resume after local midnight, free models keep working", b.Limit)
			default:
				reason = fmt.Sprintf("every usable account reached today's token limit for %s (%d per account); the model resumes after local midnight", q.model, b.Limit)
			}
			emit(http.StatusTooManyRequests, "")
			q.rateErr(untilLocalMidnight(), reason, "")
			return
		}
	}
	emit(http.StatusServiceUnavailable, "")
	msg := fmt.Sprintf("no usable account for realm '%s': all are disabled, cooling down, expired or parked by the daily token limit%s - add or enable one at the dashboard (/)",
		q.realm, h.unavailableDetail(q.realm, q.model))
	q.httpErr(http.StatusServiceUnavailable, msg, "server_error")
}

// ---------------------------------------------------- outbound identity switch

const maxProductSwitches = 4

type switchEntry struct {
	count int
	last  time.Time
}

type switchLog struct {
	mu sync.Mutex
	m  map[string]switchEntry
}

func (s *switchLog) count(uid, model string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.m[uid+"\x00"+model]
	if time.Since(e.last) > time.Minute {
		return 0
	}
	return e.count
}

func (h *Handler) resetSwitch(uid, model string) {
	h.sw.mu.Lock()
	delete(h.sw.m, uid+"\x00"+model)
	h.sw.mu.Unlock()
}

// trySwitchProduct moves a rate-limited account to the next allowed outbound
// identity (workbuddy -> vscode -> cli): another identity is another quota
// line. At most maxProductSwitches per request window.
func (h *Handler) trySwitchProduct(acc *pool.Account, model string) bool {
	n := h.sw.count(acc.UID, model)
	if n >= maxProductSwitches {
		return false
	}
	current := identity.NormalizeProduct(acc.Record().Product)
	allowed := h.Settings.AutoSwitchProducts()
	seq := []string{identity.ProductDesktop, identity.ProductVSCode, identity.ProductCLI}
	start := -1
	for i, p := range seq {
		if p == current {
			start = i
		}
	}
	target := ""
	for off := 1; off <= len(seq); off++ {
		c := seq[(start+off+len(seq))%len(seq)]
		if c == current {
			continue
		}
		for _, a := range allowed {
			if a == c {
				target = c
			}
		}
		if target != "" {
			break
		}
	}
	if target == "" {
		return false
	}
	rec, ok := h.Pool.Update(acc.UID, func(r *accounts.Record) { r.Product = target })
	if !ok {
		return false
	}
	h.persistRecord(rec)
	h.sw.mu.Lock()
	if h.sw.m == nil || len(h.sw.m) > 500 {
		h.sw.m = map[string]switchEntry{}
	}
	h.sw.m[acc.UID+"\x00"+model] = switchEntry{count: n + 1, last: time.Now()}
	h.sw.mu.Unlock()
	h.logger().Warn("429: switching outbound identity", "account", short(acc.UID), "from", current, "to", target, "n", n+1)
	return true
}

// gatewayRejectionCooldown is how long an account is parked after the API
// gateway refused a request outright. Short on purpose: the refusals arrive in
// bursts and clear on their own.
const gatewayRejectionCooldown = 30 * time.Second
