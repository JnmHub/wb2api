package mistral

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
)

// ErrBillingForbidden indicates HTTP 403 on /v1/billing/budget: the key lacks
// see_org_inference_usage permission for billing reads, while inference itself
// may still work normally. Callers must NOT park the key on this error.
var ErrBillingForbidden = errors.New("该 Key 无账单查看权限 (HTTP 403)，推理功能不受影响")

var planDisplayNames = map[string]string{
	"FREE":       "Free",
	"INDIVIDUAL": "Pro",
	"EDU":        "Student",
	"TEAM":       "Team",
	"SCALE":      "Scale",
}

// BudgetDetail is one official monthly budget returned by GET /v1/billing/budget.
type BudgetDetail struct {
	InitialBudget   float64
	UsagePercentage float64
	UsedUSD         float64
	RemainingUSD    float64
	Currency        string
	ResetAt         string
	ResetUnix       int64
	PaygEnabled     *bool
	// Flat is the top-level summary the endpoint repeats after the two named
	// budgets ({"usage_percentage", "initial_budget"}). That summary tracks the
	// API budget only, so a caller that sees it move must not read it as "the
	// key still spends whichever budget it is bound to".
	Flat bool
}

// Which allowance a chat call draws from is decided by the outbound body's
// "metadata" block, not by the transport, the bearer or the UA: see metadata.go
// for the mitmproxy capture of vibe-acp 3.1.5 and the replay table behind it.
//
// BudgetSnapshot holds the real-time billing state from Mistral's official
// /v1/billing/budget and /v1/billing/subscription endpoints.
type BudgetSnapshot struct {
	Vibe        *BudgetDetail
	API         *BudgetDetail
	PlanName    string
	PlanStatus  string
	PaygEnabled bool
	VibePayg    *bool
	APIPayg     *bool
	Currency    string
	FetchedAt   time.Time
}

// Budget queries Mistral's official GET /v1/billing/budget (returning both
// vibe_budget and api_budget when present) and best-effort enriches plan/PAYG
// info from GET /v1/billing/subscription.
func (c *Client) Budget(ctx context.Context, key string) (*BudgetSnapshot, error) {
	resp, err := c.Do(ctx, http.MethodGet, c.base()+BudgetPath, authHeaders(key), nil)
	if err != nil {
		return nil, fmt.Errorf("mistral 预算查询失败: %w", err)
	}
	if resp.Status == http.StatusUnauthorized {
		return nil, ErrKeyRejected
	}
	if resp.Status == http.StatusForbidden {
		return nil, ErrBillingForbidden
	}
	if !resp.OK() {
		return nil, fmt.Errorf("mistral 预算查询失败（HTTP %d）: %s", resp.Status, resp.Message)
	}
	if resp.Raw == nil {
		return nil, errors.New("mistral 预算响应格式无效")
	}

	snap := &BudgetSnapshot{
		Currency:  "USD",
		FetchedAt: time.Now().UTC(),
	}
	if rawVibe, ok := resp.Raw["vibe_budget"].(map[string]any); ok {
		snap.Vibe = parseBudgetDetail(rawVibe)
	}
	if rawAPI, ok := resp.Raw["api_budget"].(map[string]any); ok {
		snap.API = parseBudgetDetail(rawAPI)
	}
	// Flat single-budget response shape fallback.
	if snap.Vibe == nil && snap.API == nil {
		if d := parseBudgetDetail(resp.Raw); d != nil {
			d.Flat = true
			snap.API = d
		}
	}
	if snap.Vibe == nil && snap.API == nil {
		return nil, errors.New("mistral 预算响应缺少额度字段")
	}
	if snap.Vibe != nil && snap.Vibe.Currency != "" {
		snap.Currency = snap.Vibe.Currency
	} else if snap.API != nil && snap.API.Currency != "" {
		snap.Currency = snap.API.Currency
	}

	// Best-effort subscription enrichment (plan name & PAYG flags).
	if subResp, subErr := c.Do(ctx, http.MethodGet, c.base()+SubscriptionPath, authHeaders(key), nil); subErr == nil && subResp.OK() && subResp.Data != nil {
		rawPlan := firstNonEmpty(asString(subResp.Data["plan_name"]), asString(subResp.Data["plan"]), asString(subResp.Data["name"]))
		if mapped, ok := planDisplayNames[strings.ToUpper(rawPlan)]; ok {
			snap.PlanName = mapped
		} else {
			snap.PlanName = rawPlan
		}
		snap.PlanStatus = firstNonEmpty(asString(subResp.Data["status"]), asString(subResp.Data["state"]))
		if v, ok := subResp.Data["payg_enabled"].(bool); ok {
			snap.APIPayg = &v
		}
		if v, ok := subResp.Data["vibe_payg_enabled"].(bool); ok {
			snap.VibePayg = &v
		}
	}
	return snap, nil
}

func parseBudgetDetail(m map[string]any) *BudgetDetail {
	if len(m) == 0 {
		return nil
	}
	initial, hasInitial := floatValue(m["initial_budget"])
	pct, hasPct := floatValue(m["usage_percentage"])
	if !hasInitial && !hasPct {
		return nil
	}
	if pct < 0 {
		pct = 0
	}
	if initial < 0 {
		initial = 0
	}
	used := 0.0
	rem := 0.0
	if initial > 0 {
		used = round4(initial * pct / 100.0)
		if pct < 100 {
			rem = round4(initial * (100.0 - pct) / 100.0)
		}
	}
	cur := strings.ToUpper(strings.TrimSpace(asString(m["currency"])))
	if cur == "" {
		cur = "USD"
	}
	resetStr := strings.TrimSpace(asString(m["reset_at"]))
	d := &BudgetDetail{
		InitialBudget:   round4(initial),
		UsagePercentage: math.Round(pct*100) / 100,
		UsedUSD:         used,
		RemainingUSD:    rem,
		Currency:        cur,
		ResetAt:         resetStr,
		ResetUnix:       parseResetUnix(resetStr),
	}
	if b, ok := m["payg_enabled"].(bool); ok {
		d.PaygEnabled = &b
	}
	return d
}

func parseResetUnix(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Unix()
		}
	}
	return 0
}

// ActiveDetail returns the BudgetDetail matching the requested scope, falling
// back to the other budget if only one was reported.
func (s *BudgetSnapshot) ActiveDetail(scope string) (*BudgetDetail, bool) {
	if s == nil {
		return nil, false
	}
	if ScopeName(scope) == ScopeVibe {
		if s.Vibe != nil {
			return s.Vibe, true
		}
		if s.API != nil {
			return s.API, false
		}
		return nil, false
	}
	if s.API != nil {
		return s.API, false
	}
	if s.Vibe != nil {
		return s.Vibe, true
	}
	return nil, false
}

// PaygEnabledFor reports whether pay-as-you-go is active for scope.
func (s *BudgetSnapshot) PaygEnabledFor(scope string) bool {
	if s == nil {
		return false
	}
	d, isVibe := s.ActiveDetail(scope)
	if d != nil && d.PaygEnabled != nil {
		return *d.PaygEnabled
	}
	if isVibe && s.VibePayg != nil {
		return *s.VibePayg
	}
	if !isVibe && s.APIPayg != nil {
		return *s.APIPayg
	}
	return s.PaygEnabled
}

func detailToMap(d *BudgetDetail) map[string]any {
	if d == nil {
		return nil
	}
	out := map[string]any{
		"initial_budget":   d.InitialBudget,
		"usage_percentage": d.UsagePercentage,
		"used_usd":         d.UsedUSD,
		"remaining_usd":    d.RemainingUSD,
		"currency":         d.Currency,
	}
	if d.ResetAt != "" {
		out["reset_at"] = d.ResetAt
	}
	if d.ResetUnix > 0 {
		out["reset_unix"] = d.ResetUnix
	}
	if d.PaygEnabled != nil {
		out["payg_enabled"] = *d.PaygEnabled
	}
	return out
}

// ApplyBudgetSnapshot writes Mistral's real official /v1/billing/budget data
// onto a copy of rec, synchronizing faceUsd, usedUsd, creditUsd, resetAt, and
// paygEnabled for the active scope while preserving both vibe and api details.
func ApplyBudgetSnapshot(rec *accounts.Record, snap *BudgetSnapshot, now time.Time) *accounts.Record {
	if rec == nil || snap == nil {
		return rec
	}
	scope := ScopeOfRecord(rec)
	active, _ := snap.ActiveDetail(scope)
	payg := snap.PaygEnabledFor(scope)
	return WithMistralFields(rec, func(fields map[string]any) {
		if snap.PlanName != "" {
			fields["plan"] = snap.PlanName
		}
		fields["paygEnabled"] = payg
		fields["billingProbedAt"] = now.Unix()
		official := map[string]any{
			"source":     "mistral_billing_budget",
			"fetched_at": now.Unix(),
		}
		if snap.Vibe != nil {
			vibe := detailToMap(snap.Vibe)
			vibe["payg_enabled"] = snap.PaygEnabledFor(ScopeVibe)
			official["vibe"] = vibe
		}
		if snap.API != nil {
			api := detailToMap(snap.API)
			api["payg_enabled"] = snap.PaygEnabledFor(ScopeStudio)
			official["api"] = api
		}
		fields["officialBudget"] = official

		if active != nil {
			if active.InitialBudget > 0 {
				fields["faceUsd"] = active.InitialBudget
			}
			fields["usedUsd"] = active.UsedUSD
			fields["creditUsd"] = active.RemainingUSD
			fields["usageMonth"] = now.UTC().Format("2006-01")
			if active.ResetUnix > 0 {
				fields["resetAt"] = active.ResetUnix
			}
		}
	})
}

// SyncScopeFromOfficial updates faceUsd/usedUsd/creditUsd/resetAt when an
// operator switches a Mistral key between Vibe and Studio and official budget
// details for the newly chosen scope were already cached.
func SyncScopeFromOfficial(fields map[string]any, scope string) bool {
	official, ok := fields["officialBudget"].(map[string]any)
	if !ok {
		return false
	}
	key := "api"
	if ScopeName(scope) == ScopeVibe {
		key = "vibe"
	}
	sub, ok := official[key].(map[string]any)
	if !ok {
		return false
	}
	if initB, ok := floatValue(sub["initial_budget"]); ok && initB > 0 {
		fields["faceUsd"] = initB
	} else {
		fields["faceUsd"] = FaceFor(scope)
	}
	if used, ok := floatValue(sub["used_usd"]); ok {
		fields["usedUsd"] = used
	}
	if rem, ok := floatValue(sub["remaining_usd"]); ok {
		fields["creditUsd"] = rem
	}
	if ru, ok := intValue(sub["reset_unix"]); ok && ru > 0 {
		fields["resetAt"] = ru
	}
	if p, ok := sub["payg_enabled"].(bool); ok {
		fields["paygEnabled"] = p
	}
	return true
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

// WalletSummary is one key's effective state for one of Mistral's two monthly
// wallets (vibe or studio/api), combining official /v1/billing/budget data when
// present with local accounting / defaults when not yet probed.
type WalletSummary struct {
	FaceUSD  float64
	SpentUSD float64
	LeftUSD  float64
	UsedPct  float64
	Payg     bool
	Official bool
}

func (w WalletSummary) Exhausted() bool { return !w.Payg && w.LeftUSD <= 0 }

// DualWalletState returns both monthly wallets (vibe $300 and api/studio $30)
// carried by a single Mistral key. Every Mistral key holds both allowances;
// official /v1/billing/budget snapshots are used when available, with local
// active-scope spend folded in when it exceeds the last official reading.
func DualWalletState(rec *accounts.Record) (vibe WalletSummary, api WalletSummary) {
	vibe = WalletSummary{FaceUSD: DefaultFaceVibe, LeftUSD: DefaultFaceVibe}
	api = WalletSummary{FaceUSD: DefaultFaceStudio, LeftUSD: DefaultFaceStudio}
	if rec == nil {
		return vibe, api
	}
	fields := MistralFields(rec)
	activeScope := ScopeOfRecord(rec)
	usage := ReadUsage(rec)
	topPayg, _ := fields["paygEnabled"].(bool)

	readOfficial := func(sub map[string]any, fallbackFace float64, active bool) (WalletSummary, bool) {
		if len(sub) == 0 {
			return WalletSummary{}, false
		}
		face := fallbackFace
		if v, ok := floatValue(sub["initial_budget"]); ok && v > 0 {
			face = v
		}
		used, hasUsed := floatValue(sub["used_usd"])
		rem, hasRem := floatValue(sub["remaining_usd"])
		pct, hasPct := floatValue(sub["usage_percentage"])
		if !hasUsed && hasPct && face > 0 {
			used = round4(face * pct / 100.0)
		}
		if !hasRem {
			if face > 0 {
				rem = math.Max(0, face-used)
			}
		}
		if !hasPct && face > 0 {
			pct = math.Min(100, used/face*100)
		}
		// Older snapshots stored subscription PAYG only on the active scope.
		payg := active && topPayg
		if b, ok := sub["payg_enabled"].(bool); ok {
			payg = b
		}
		return WalletSummary{
			FaceUSD:  round4(face),
			SpentUSD: round4(math.Max(0, used)),
			LeftUSD:  round4(math.Max(0, rem)),
			UsedPct:  math.Round(math.Max(0, math.Min(100, pct))*100) / 100,
			Payg:     payg,
			Official: true,
		}, true
	}

	var hasOfficialVibe, hasOfficialAPI bool
	if official, ok := fields["officialBudget"].(map[string]any); ok {
		if sub, ok := official["vibe"].(map[string]any); ok {
			if w, ok := readOfficial(sub, DefaultFaceVibe, activeScope != ScopeStudio); ok {
				vibe, hasOfficialVibe = w, true
			}
		}
		if sub, ok := official["api"].(map[string]any); ok {
			if w, ok := readOfficial(sub, DefaultFaceStudio, activeScope == ScopeStudio); ok {
				api, hasOfficialAPI = w, true
			}
		}
	}

	applyLocal := func(w *WalletSummary, hasOfficial bool) {
		if !hasOfficial {
			face := FaceUSDOf(rec)
			if face > 0 {
				w.FaceUSD = round4(face)
			}
			spent := math.Max(0, usage.SpentUSD)
			left := math.Max(0, w.FaceUSD-spent)
			if rawCredit, ok := floatValue(fields["creditUsd"]); ok && rawCredit >= 0 {
				left = rawCredit
				if w.FaceUSD > 0 && w.FaceUSD >= left {
					spent = w.FaceUSD - left
				}
			}
			w.SpentUSD = round4(spent)
			w.LeftUSD = round4(left)
			if w.FaceUSD > 0 {
				w.UsedPct = math.Round(math.Min(100, w.SpentUSD/w.FaceUSD*100)*100) / 100
			}
			w.Payg = topPayg
			return
		}
		// Fold incremental local usage accrued after the last official probe.
		if usage.SpentUSD > w.SpentUSD+0.0001 && w.FaceUSD > 0 {
			w.SpentUSD = round4(math.Min(w.FaceUSD, usage.SpentUSD))
			w.LeftUSD = round4(math.Max(0, w.FaceUSD-w.SpentUSD))
			w.UsedPct = math.Round(math.Min(100, w.SpentUSD/w.FaceUSD*100)*100) / 100
		}
	}

	if activeScope == ScopeStudio {
		applyLocal(&api, hasOfficialAPI)
	} else {
		applyLocal(&vibe, hasOfficialVibe)
	}
	return vibe, api
}

// HasAnyBudget reports whether either of the key's two monthly wallets still
// has positive remaining balance or PAYG enabled.
func HasAnyBudget(rec *accounts.Record) bool {
	if rec == nil {
		return false
	}
	vibe, api := DualWalletState(rec)
	return !vibe.Exhausted() || !api.Exhausted()
}

// MarkWalletExhausted records that one wallet (vibe or studio) returned HTTP
// 402 exhausted, zeroing only that wallet while preserving the other wallet.
func MarkWalletExhausted(rec *accounts.Record, spentScope string, now time.Time) *accounts.Record {
	if rec == nil {
		return nil
	}
	spent := ScopeName(spentScope)
	if spent == "" {
		spent = ScopeOfRecord(rec)
	}
	vibe, api := DualWalletState(rec)
	return WithMistralFields(rec, func(fields map[string]any) {
		official := map[string]any{}
		if existing, ok := fields["officialBudget"].(map[string]any); ok {
			for k, v := range existing {
				official[k] = v
			}
		}
		if official["source"] == nil {
			official["source"] = "local_402"
		}
		if _, hasVibe := official["vibe"]; !hasVibe {
			official["vibe"] = map[string]any{
				"initial_budget":   vibe.FaceUSD,
				"used_usd":         vibe.SpentUSD,
				"remaining_usd":    vibe.LeftUSD,
				"usage_percentage": vibe.UsedPct,
				"currency":         "USD",
			}
		}
		if _, hasAPI := official["api"]; !hasAPI {
			official["api"] = map[string]any{
				"initial_budget":   api.FaceUSD,
				"used_usd":         api.SpentUSD,
				"remaining_usd":    api.LeftUSD,
				"usage_percentage": api.UsedPct,
				"currency":         "USD",
			}
		}
		key := "api"
		face := api.FaceUSD
		if spent == ScopeVibe {
			key = "vibe"
			face = vibe.FaceUSD
		}
		if face <= 0 {
			face = FaceFor(spent)
		}
		sub := map[string]any{}
		if existing, ok := official[key].(map[string]any); ok {
			for k, v := range existing {
				sub[k] = v
			}
		}
		sub["initial_budget"] = face
		sub["used_usd"] = face
		sub["remaining_usd"] = 0.0
		sub["usage_percentage"] = 100.0
		sub["payg_enabled"] = false
		official[key] = sub
		fields["officialBudget"] = official

		if ScopeOfRecord(rec) == spent {
			fields["faceUsd"] = face
			fields["usedUsd"] = face
			fields["creditUsd"] = 0.0
			fields["usageMonth"] = now.UTC().Format("2006-01")
		}
	})
}

// SwitchScope changes a Mistral record's active billing scope (vibe <-> studio)
// and synchronizes top-level faceUsd/usedUsd/creditUsd from cached official
// budget data (or scope defaults when not yet probed).
func SwitchScope(rec *accounts.Record, nextScope string) *accounts.Record {
	if rec == nil {
		return nil
	}
	next := ScopeName(nextScope)
	if next == "" {
		return rec
	}
	return WithMistralFields(rec, func(fields map[string]any) {
		fields["scope"] = next
		delete(fields, "kind")
		if !SyncScopeFromOfficial(fields, next) {
			face := FaceFor(next)
			fields["faceUsd"] = face
			fields["usedUsd"] = 0.0
			fields["creditUsd"] = face
			delete(fields, "paygEnabled")
		}
	})
}

// HealQuotaRejection clears stale rejectedReason values written by older
// versions on HTTP 402 ("额度耗尽..."). True auth rejections (401/403 or manual
// blocks) are left untouched.
func HealQuotaRejection(rec *accounts.Record, now time.Time) (*accounts.Record, bool) {
	if rec == nil || !realm.IsMistral(rec.Realm) {
		return rec, false
	}
	reason := strings.TrimSpace(RejectedReason(rec))
	if !strings.HasPrefix(reason, "额度耗尽") {
		return rec, false
	}
	healed := WithRejection(rec, "", now)
	healed = WithMistralFields(healed, func(fields map[string]any) {
		fields["billingNote"] = "quota_recovered"
	})
	return healed, true
}
