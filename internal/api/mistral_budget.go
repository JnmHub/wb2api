package api

import (
	"math"
	"time"

	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
)

// The mistral channel spends two monthly allowances that both reset at the
// start of the month (UTC). The panel must be able to say, per key and per
// channel, "this budget is gone, that one still has room", because the pool
// switches between the two instead of parking the account (see
// pool.MistralExclusions and MistralBudget below).

// mistralBudgetView renders one mistral record's budget for the panel: which
// scope it spends, the monthly allowance, the estimated spend and what is left.
// A record whose spend crossed the allowance is reported as exhausted, which is
// exactly what the pool reads before it considers switching scope.
func mistralBudgetView(rec *accounts.Record, now time.Time) map[string]any {
	if rec == nil || !realm.IsMistral(rec.Realm) {
		return nil
	}
	scope := mistral.ScopeOfRecord(rec)
	face := mistral.FaceUSDOf(rec)
	usage := mistral.ReadUsage(rec)
	left, _ := mistral.RemainingUSD(rec)
	fields := mistral.MistralFields(rec)
	payg, _ := fields["paygEnabled"].(bool)
	planName := mistral.MistralStringOf(fields, "plan")
	refreshAt := mistralMonthStart(now).Unix()
	if rawReset, ok := numberOf(fields["resetAt"]); ok && rawReset > float64(now.Unix()) {
		refreshAt = int64(rawReset)
	}
	usedPct := 0.0
	if face > 0 {
		usedPct = math.Min(100, usage.SpentUSD/face*100)
	}
	out := map[string]any{
		"scope":       scope,
		"scope_label": scopeLabel(scope),
		"face_usd":    round2(face),
		"spent_usd":   round2(usage.SpentUSD),
		"left_usd":    round2(left),
		"used_pct":    round2(usedPct),
		"exhausted":   !payg && left <= 0,
		// The renewal the panel prints on a parked key: official reset_at when
		// reported by /v1/billing/budget, otherwise first day of next month UTC.
		"refresh_at":   refreshAt,
		"last_used":    usage.LastUsed.Unix(),
		"requests":     usage.Requests,
		"rejected":     mistral.RejectedReason(rec),
		"plan":         planName,
		"payg_enabled": payg,
	}
	if ts, ok := numberOf(fields["billingProbedAt"]); ok && ts > 0 {
		out["billing_probed_at"] = int64(ts)
	}
	if official, ok := fields["officialBudget"].(map[string]any); ok {
		out["official"] = true
		if v, ok := official["vibe"].(map[string]any); ok {
			out["vibe_official"] = v
		}
		if a, ok := official["api"].(map[string]any); ok {
			out["api_official"] = a
		}
	}
	vibeWallet, apiWallet := mistral.DualWalletState(rec)
	out["vibe"] = map[string]any{
		"face_usd":     round2(vibeWallet.FaceUSD),
		"spent_usd":    round2(vibeWallet.SpentUSD),
		"left_usd":     round2(vibeWallet.LeftUSD),
		"used_pct":     round2(vibeWallet.UsedPct),
		"payg_enabled": vibeWallet.Payg,
		"official":     vibeWallet.Official,
		"exhausted":    !vibeWallet.Payg && vibeWallet.LeftUSD <= 0,
	}
	out["api"] = map[string]any{
		"face_usd":     round2(apiWallet.FaceUSD),
		"spent_usd":    round2(apiWallet.SpentUSD),
		"left_usd":     round2(apiWallet.LeftUSD),
		"used_pct":     round2(apiWallet.UsedPct),
		"payg_enabled": apiWallet.Payg,
		"official":     apiWallet.Official,
		"exhausted":    !apiWallet.Payg && apiWallet.LeftUSD <= 0,
	}
	out["total_face_usd"] = round2(vibeWallet.FaceUSD + apiWallet.FaceUSD)
	out["total_left_usd"] = round2(vibeWallet.LeftUSD + apiWallet.LeftUSD)
	// Both allowances are spendable, and which one a call draws from depends on
	// the request body's metadata block (mistral.StampMetadata stamps it when
	// routing to Vibe). The panel therefore shows both live budgets per key.
	out["vibe_billable"] = true
	out["billing_route"] = "metadata"
	return out
}

func scopeLabel(scope string) string {
	switch mistral.ScopeName(scope) {
	case mistral.ScopeVibe:
		return "Vibe $300"
	case mistral.ScopeStudio:
		return "直连 $30"
	}
	return "未绑定"
}

// mistralMonthStart is the beginning of the next allowance period: the first
// instant of next month, UTC. On the first of the month it is a month ahead, so
// the panel never prints a reset already in the past.
func mistralMonthStart(now time.Time) time.Time {
	u := now.UTC()
	return time.Date(u.Year(), u.Month()+1, 1, 0, 0, 0, 0, time.UTC)
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

// mistralSummary aggregates the mistral channel's two monthly budgets so the
// account list can show them above the table: how much the Vibe allowance has
// left, how much the ordinary API allowance has left, and whether either side
// is spent. An exhausted side is what makes the pool switch scopes rather than
// park the key (pool.MistralExclusions), so the panel has to show it plainly.
func (a *Accounts) mistralSummary(now time.Time) map[string]any {
	scopes := map[string]map[string]any{}
	view := func(scope string) map[string]any {
		if scopes[scope] == nil {
			scopes[scope] = map[string]any{
				"scope": scope, "label": scopeLabel(scope), "keys": 0, "ready": 0,
				"exhausted": 0, "face_usd": 0.0, "spent_usd": 0.0, "left_usd": 0.0,
				"refresh_at": mistralMonthStart(now).Unix(),
			}
		}
		return scopes[scope]
	}
	total, enabled, exhaustedAll := 0, 0, 0
	usable := map[string]int{}
	for _, acc := range a.Pool.All() {
		if acc == nil {
			continue
		}
		rec := acc.Record()
		if !realm.IsMistral(rec.Realm) {
			continue
		}
		total++
		scope := mistral.ScopeOfRecord(rec)
		row := view(scope)
		row["keys"] = row["keys"].(int) + 1
		row["face_usd"] = row["face_usd"].(float64) + mistral.FaceUSDOf(rec)
		usage := mistral.ReadUsage(rec)
		row["spent_usd"] = row["spent_usd"].(float64) + usage.SpentUSD
		left, _ := mistral.RemainingUSD(rec)
		row["left_usd"] = row["left_usd"].(float64) + left
		if left <= 0 {
			row["exhausted"] = row["exhausted"].(int) + 1
		}
		if !rec.IsEnabled() {
			continue
		}
		enabled++
		if acc.Ready("", now) {
			row["ready"] = row["ready"].(int) + 1
			usable[scope]++
		}
	}
	// Every enabled key is spent: no scope can serve a mistral request, which is
	// the only state in which the channel is cooled to the next allowance.
	for scope, row := range scopes {
		if usable[scope] == 0 && row["exhausted"].(int) > 0 {
			exhaustedAll++
		}
	}
	// A scope the pool can still draw from wins: the panel shows the fallback
	// order the scheduler will actually use.
	preferred := ""
	for _, s := range []string{mistral.ScopeVibe, mistral.ScopeStudio} {
		if usable[s] > 0 {
			preferred = s
			break
		}
	}
	order := make([]any, 0, 2)
	for _, s := range []string{mistral.ScopeVibe, mistral.ScopeStudio} {
		row := view(s)
		row["face_usd"] = round2(row["face_usd"].(float64))
		row["spent_usd"] = round2(row["spent_usd"].(float64))
		row["left_usd"] = round2(row["left_usd"].(float64))
		order = append(order, row)
	}
	return map[string]any{
		"keys": total, "enabled": enabled, "scopes": order, "preferred": preferred,
		"all_exhausted": total > 0 && len(usable) == 0,
		"refresh_at":    mistralMonthStart(now).Unix(),
		// Both bars are live budgets. Which one a call spends is decided by the
		// outbound body's metadata block (see mistral.StampMetadata), so neither
		// side is ever marked dead in the panel.
		"vibe_billable": true,
		"billing_route": "metadata",
	}
}
