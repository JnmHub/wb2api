package custom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"wb2api/internal/store/accounts"
)

const (
	// PlatformAuto probes sub2api, new-api, OpenAI billing, and generic balance endpoints.
	PlatformAuto = "auto"
	// PlatformSub2API queries Wei-Shaw/sub2api GET /v1/usage.
	PlatformSub2API = "sub2api"
	// PlatformNewAPI queries QuantumNous/new-api GET /api/usage/token (with dashboard/billing fallback).
	PlatformNewAPI = "newapi"
	PlatformOpenDesign = "opendesign"

	// newAPIQuotaPerUnit is QuantumNous/new-api's standard quota divisor ($1.00 = 500,000 quota units).
	newAPIQuotaPerUnit = 500000.0
	// newAPIUnlimitedSentinel is the hard_limit_usd value returned by new-api for unlimited tokens.
	newAPIUnlimitedSentinel = 99999999.0
)

// NormalizePlatform canonicalizes a custom channel's platform_type setting.
func NormalizePlatform(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "auto":
		return PlatformAuto
	case "sub2api", "sub-2-api":
		return PlatformSub2API
	case "newapi", "new-api", "oneapi", "one-api":
		return PlatformNewAPI
	default:
		return strings.ToLower(strings.TrimSpace(s))
	}
}

// ValidPlatform reports whether s is a supported custom channel platform_type.
func ValidPlatform(s string) bool {
	switch NormalizePlatform(s) {
	case PlatformAuto, PlatformSub2API, PlatformNewAPI, PlatformOpenDesign:
		return true
	default:
		return false
	}
}

// Balance is the normalized USD balance snapshot returned for a custom channel key.
type Balance struct {
	Remain           float64
	Total            float64
	Used             float64
	Unit             string
	Unlimited        bool
	Plan             string
	DetectedPlatform string
	Endpoint         string
	ExpiresAt        int64
}

// RootURL strips API suffix segments (/chat/completions, /models, /v1) from a
// base URL while preserving host and any reverse-proxy subpath prefix.
func RootURL(baseURL string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if b == "" {
		return ""
	}
	low := strings.ToLower(b)
	for _, suf := range []string{"/chat/completions", "/models", "/usage"} {
		if strings.HasSuffix(low, suf) {
			b = strings.TrimRight(b[:len(b)-len(suf)], "/")
			low = strings.ToLower(b)
		}
	}
	if strings.HasSuffix(low, "/v1") {
		b = strings.TrimRight(b[:len(b)-len("/v1")], "/")
	}
	return b
}

// FetchBalance queries the USD balance for a custom channel API key according
// to platformType. OpenDesign inference credentials cannot read the wallet.
func FetchBalance(ctx context.Context, client *http.Client, baseURL, key, platformType string, extraHeaders map[string]string) (Balance, error) {
	root := RootURL(baseURL)
	if root == "" {
		return Balance{}, errors.New("base URL is required")
	}
	key = StripBearer(key)
	if key == "" {
		return Balance{}, errors.New("API key is required")
	}
	if client == nil {
		client = &http.Client{Timeout: DefaultTimeout}
	}

	switch NormalizePlatform(platformType) {
	case PlatformOpenDesign:
		return Balance{}, errors.New("OpenDesign 推理 Key 无法读取钱包余额；请在 OpenDesign 控制台查看")
	case PlatformSub2API:
		return probeSub2API(ctx, client, root, key, extraHeaders)
	case PlatformNewAPI:
		b, err := probeNewAPIToken(ctx, client, root, key, extraHeaders)
		if err == nil {
			return b, nil
		}
		if b2, err2 := probeOpenAIBilling(ctx, client, root, key, extraHeaders, PlatformNewAPI); err2 == nil {
			return b2, nil
		}
		return Balance{}, err
	default:
		return probeAutoBalance(ctx, client, root, key, extraHeaders)
	}
}

func probeAutoBalance(ctx context.Context, client *http.Client, root, key string, extraHeaders map[string]string) (Balance, error) {
	type probeFn struct {
		name string
		fn   func() (Balance, error)
	}
	probes := []probeFn{
		{"sub2api", func() (Balance, error) { return probeSub2API(ctx, client, root, key, extraHeaders) }},
		{"newapi", func() (Balance, error) { return probeNewAPIToken(ctx, client, root, key, extraHeaders) }},
		{"openai-billing", func() (Balance, error) {
			return probeOpenAIBilling(ctx, client, root, key, extraHeaders, "openai-billing")
		}},
		{"credit-grants", func() (Balance, error) { return probeCreditGrants(ctx, client, root, key, extraHeaders) }},
		{"credits", func() (Balance, error) { return probeOpenRouterCredits(ctx, client, root, key, extraHeaders) }},
		{"balance", func() (Balance, error) { return probeGenericBalance(ctx, client, root, key, extraHeaders) }},
	}
	var errs []string
	for _, p := range probes {
		if ctx.Err() != nil {
			return Balance{}, ctx.Err()
		}
		b, err := p.fn()
		if err == nil {
			return b, nil
		}
		errs = append(errs, p.name+": "+err.Error())
	}
	return Balance{}, fmt.Errorf("自动探测余额失败（%s）", strings.Join(errs, "; "))
}

func doBalanceGET(ctx context.Context, client *http.Client, urlStr, key string, extraHeaders map[string]string, withXAPIKey bool) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	if withXAPIKey {
		req.Header.Set("x-api-key", key)
	}
	for hk, hv := range extraHeaders {
		k := strings.TrimSpace(hk)
		if k == "" {
			continue
		}
		if strings.TrimSpace(hv) == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, strings.TrimSpace(hv))
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

// probeSub2API calls Wei-Shaw/sub2api GET /v1/usage.
func probeSub2API(ctx context.Context, client *http.Client, root, key string, extraHeaders map[string]string) (Balance, error) {
	status, body, err := doBalanceGET(ctx, client, root+"/v1/usage", key, extraHeaders, true)
	if err != nil {
		return Balance{}, err
	}
	if status < 200 || status >= 300 {
		return Balance{}, fmt.Errorf("HTTP %d", status)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil || doc == nil {
		return Balance{}, errors.New("invalid JSON")
	}
	// Guard against error payloads wrapped in HTTP 200.
	if _, hasErr := doc["error"]; hasErr && doc["remaining"] == nil && doc["balance"] == nil && doc["quota"] == nil {
		return Balance{}, errors.New("upstream returned error object")
	}

	b := Balance{
		Unit:             "USD",
		DetectedPlatform: PlatformSub2API,
		Endpoint:         "/v1/usage",
	}
	if plan, _ := doc["planName"].(string); strings.TrimSpace(plan) != "" {
		b.Plan = strings.TrimSpace(plan)
	}
	if exp := parseFlexibleUnix(doc["expires_at"]); exp > 0 {
		b.ExpiresAt = exp
	}

	// Read usage.total.actual_cost (or cost) when available.
	var usageTotalCost float64
	if usageObj, ok := doc["usage"].(map[string]any); ok {
		if totalObj, ok := usageObj["total"].(map[string]any); ok {
			if c, ok := anyFloat(totalObj["actual_cost"]); ok {
				usageTotalCost = c
			} else if c, ok := anyFloat(totalObj["cost"]); ok {
				usageTotalCost = c
			}
		}
	}

	// 1. Quota-limited key mode: {"mode":"quota_limited", "quota":{"limit":..,"used":..,"remaining":..,"unit":"USD"}, "remaining":..}
	if q, ok := doc["quota"].(map[string]any); ok {
		rem, hasRem := anyFloat(q["remaining"])
		lim, hasLim := anyFloat(q["limit"])
		used, hasUsed := anyFloat(q["used"])
		if !hasRem {
			rem, hasRem = anyFloat(doc["remaining"])
		}
		if hasRem || (hasLim && hasUsed) {
			if !hasRem && hasLim {
				rem = math.Max(0, lim-used)
			}
			b.Remain = math.Max(0, rem)
			b.Total = math.Max(0, lim)
			if hasUsed {
				b.Used = math.Max(0, used)
			} else if lim > 0 {
				b.Used = math.Max(0, lim-b.Remain)
			}
			if b.Plan == "" {
				b.Plan = "限额 Key"
			}
			return b, nil
		}
	}

	// 2. Subscription mode: {"subscription":{"monthly_limit_usd":..,"monthly_usage_usd":.., ...}, "remaining":..}
	if sub, ok := doc["subscription"].(map[string]any); ok {
		var hasUsed bool
		if exp := parseFlexibleUnix(sub["expires_at"]); exp > 0 && b.ExpiresAt == 0 {
			b.ExpiresAt = exp
		}
		if lim, ok := anyFloat(sub["monthly_limit_usd"]); ok && lim > 0 {
			b.Total = lim
			b.Used, hasUsed = anyFloat(sub["monthly_usage_usd"])
		} else if lim, ok := anyFloat(sub["weekly_limit_usd"]); ok && lim > 0 {
			b.Total = lim
			b.Used, hasUsed = anyFloat(sub["weekly_usage_usd"])
		} else if lim, ok := anyFloat(sub["daily_limit_usd"]); ok && lim > 0 {
			b.Total = lim
			b.Used, hasUsed = anyFloat(sub["daily_usage_usd"])
		}
		if rem, ok := anyFloat(doc["remaining"]); ok {
			b.Remain = math.Max(0, rem)
			return b, nil
		}
		if b.Total > 0 && hasUsed {
			b.Remain = math.Max(0, b.Total-b.Used)
			return b, nil
		}
	}

	// 3. Unrestricted wallet balance mode: {"remaining": 15.83, "balance": 15.83, "unit": "USD"}
	if rem, ok := anyFloat(doc["remaining"]); ok {
		b.Remain = math.Max(0, rem)
		if usageTotalCost > 0 {
			b.Used = usageTotalCost
			b.Total = b.Remain + b.Used
		}
		return b, nil
	}
	if bal, ok := anyFloat(doc["balance"]); ok {
		b.Remain = math.Max(0, bal)
		if usageTotalCost > 0 {
			b.Used = usageTotalCost
			b.Total = b.Remain + b.Used
		}
		return b, nil
	}

	return Balance{}, errors.New("unrecognized /v1/usage response")
}

// probeNewAPIToken calls QuantumNous/new-api GET /api/usage/token.
func probeNewAPIToken(ctx context.Context, client *http.Client, root, key string, extraHeaders map[string]string) (Balance, error) {
	status, body, err := doBalanceGET(ctx, client, root+"/api/usage/token", key, extraHeaders, false)
	if err != nil {
		return Balance{}, err
	}
	if status < 200 || status >= 300 {
		return Balance{}, fmt.Errorf("HTTP %d", status)
	}
	var env struct {
		Code    any             `json:"code"`
		Success *bool           `json:"success"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return Balance{}, errors.New("invalid JSON")
	}
	if env.Success != nil && !*env.Success {
		return Balance{}, fmt.Errorf("api rejected: %s", strings.TrimSpace(env.Message))
	}
	if b, ok := env.Code.(bool); ok && !b {
		return Balance{}, fmt.Errorf("api rejected: %s", strings.TrimSpace(env.Message))
	}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		return Balance{}, errors.New("missing data field")
	}
	var data struct {
		Object         string  `json:"object"`
		Name           string  `json:"name"`
		TotalGranted   float64 `json:"total_granted"`
		TotalUsed      float64 `json:"total_used"`
		TotalAvailable float64 `json:"total_available"`
		UnlimitedQuota bool    `json:"unlimited_quota"`
		ExpiresAt      int64   `json:"expires_at"`
		UserQuota      *struct {
			TotalAvailable *float64 `json:"total_available"`
			TotalUsed      float64  `json:"total_used"`
		} `json:"user_quota"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return Balance{}, errors.New("invalid token_usage data")
	}
	// Require recognizable token_usage shape so random JSON with empty data doesn't match.
	var rawMap map[string]any
	_ = json.Unmarshal(env.Data, &rawMap)
	if data.Object != "token_usage" && rawMap["total_available"] == nil && rawMap["total_granted"] == nil && rawMap["unlimited_quota"] == nil {
		return Balance{}, errors.New("not a new-api token_usage payload")
	}

	b := Balance{
		Unit:             "USD",
		DetectedPlatform: PlatformNewAPI,
		Endpoint:         "/api/usage/token",
		Plan:             strings.TrimSpace(data.Name),
	}
	if data.ExpiresAt > 0 {
		b.ExpiresAt = data.ExpiresAt
	}
	if data.UnlimitedQuota {
		if data.UserQuota != nil {
			if data.UserQuota.TotalAvailable == nil {
				return Balance{}, errors.New("user_quota missing total_available")
			}
			b.Remain = math.Max(0, *data.UserQuota.TotalAvailable/newAPIQuotaPerUnit)
			b.Used = math.Max(0, data.UserQuota.TotalUsed/newAPIQuotaPerUnit)
			b.Total = b.Remain + b.Used
			if b.Plan == "" {
				b.Plan = "用户余额"
			}
			return b, nil
		}
		b.Unlimited = true
		if b.Plan == "" {
			b.Plan = "无限额度"
		}
		return b, nil
	}

	if rawMap["total_available"] == nil {
		if rawMap["total_granted"] == nil || rawMap["total_used"] == nil {
			return Balance{}, errors.New("token_usage missing available quota")
		}
		data.TotalAvailable = data.TotalGranted - data.TotalUsed
	}
	b.Remain = math.Max(0, data.TotalAvailable/newAPIQuotaPerUnit)
	b.Used = math.Max(0, data.TotalUsed/newAPIQuotaPerUnit)
	if data.TotalGranted > 0 {
		b.Total = data.TotalGranted / newAPIQuotaPerUnit
	} else {
		b.Total = b.Remain + b.Used
	}
	return b, nil
}

// probeOpenAIBilling queries OpenAI-compatible billing endpoints supported by
// New-API, One-API, and many relay platforms:
//
//	GET /v1/dashboard/billing/subscription (or /dashboard/billing/subscription)
//	GET /v1/dashboard/billing/usage        (or /dashboard/billing/usage)
func probeOpenAIBilling(ctx context.Context, client *http.Client, root, key string, extraHeaders map[string]string, platformTag string) (Balance, error) {
	prefixes := []string{"/v1/dashboard/billing", "/dashboard/billing"}
	var lastErr error
	for _, prefix := range prefixes {
		status, body, err := doBalanceGET(ctx, client, root+prefix+"/subscription", key, extraHeaders, false)
		if err != nil {
			lastErr = err
			continue
		}
		if status < 200 || status >= 300 {
			lastErr = fmt.Errorf("HTTP %d", status)
			continue
		}
		var sub struct {
			Object             string  `json:"object"`
			HardLimitUSD       float64 `json:"hard_limit_usd"`
			SystemHardLimitUSD float64 `json:"system_hard_limit_usd"`
			SoftLimitUSD       float64 `json:"soft_limit_usd"`
			AccessUntil        int64   `json:"access_until"`
			Error              any     `json:"error"`
		}
		if err := json.Unmarshal(body, &sub); err != nil {
			lastErr = errors.New("invalid subscription JSON")
			continue
		}
		if sub.Error != nil {
			lastErr = errors.New("subscription returned error")
			continue
		}
		var rawMap map[string]any
		_ = json.Unmarshal(body, &rawMap)
		if rawMap["hard_limit_usd"] == nil && rawMap["system_hard_limit_usd"] == nil && rawMap["soft_limit_usd"] == nil {
			lastErr = errors.New("not a billing_subscription payload")
			continue
		}
		limit := sub.HardLimitUSD
		if limit <= 0 {
			limit = sub.SystemHardLimitUSD
		}
		if limit <= 0 {
			limit = sub.SoftLimitUSD
		}
		b := Balance{
			Unit:             "USD",
			DetectedPlatform: platformTag,
			Endpoint:         prefix + "/subscription",
		}
		if sub.AccessUntil > 0 {
			b.ExpiresAt = sub.AccessUntil
		}
		if limit >= newAPIUnlimitedSentinel {
			b.Unlimited = true
			b.Plan = "无限额度"
			return b, nil
		}

		// Fetch usage over the last 99 days (OpenAI billing convention; new-api ignores date range and returns total).
		now := time.Now().UTC()
		q := fmt.Sprintf("?start_date=%s&end_date=%s", now.AddDate(0, 0, -99).Format("2006-01-02"), now.AddDate(0, 0, 1).Format("2006-01-02"))
		uStatus, uBody, uErr := doBalanceGET(ctx, client, root+prefix+"/usage"+q, key, extraHeaders, false)
		var usage struct {
			TotalUsage *float64 `json:"total_usage"`
		}
		if uErr != nil || uStatus < 200 || uStatus >= 300 || json.Unmarshal(uBody, &usage) != nil || usage.TotalUsage == nil {
			lastErr = errors.New("billing usage unavailable")
			continue
		}
		// OpenAI / New-API billing/usage reports cents (amount * 100).
		usedUSD := math.Max(0, *usage.TotalUsage/100)
		b.Total = math.Max(0, limit)
		b.Used = math.Max(0, usedUSD)
		b.Remain = math.Max(0, b.Total-b.Used)
		return b, nil
	}
	if lastErr == nil {
		lastErr = errors.New("billing subscription unavailable")
	}
	return Balance{}, lastErr
}

func probeCreditGrants(ctx context.Context, client *http.Client, root, key string, extraHeaders map[string]string) (Balance, error) {
	status, body, err := doBalanceGET(ctx, client, root+"/v1/dashboard/billing/credit_grants", key, extraHeaders, false)
	if err != nil {
		return Balance{}, err
	}
	if status < 200 || status >= 300 {
		return Balance{}, fmt.Errorf("HTTP %d", status)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil || doc == nil {
		return Balance{}, errors.New("invalid JSON")
	}
	avail, hasAvail := anyFloat(doc["total_available"])
	granted, hasGranted := anyFloat(doc["total_granted"])
	used, _ := anyFloat(doc["total_used"])
	if !hasAvail && !hasGranted {
		return Balance{}, errors.New("not a credit_grants payload")
	}
	if !hasAvail {
		avail = math.Max(0, granted-used)
	}
	if granted <= 0 {
		granted = avail + used
	}
	return Balance{
		Remain:           math.Max(0, avail),
		Total:            math.Max(0, granted),
		Used:             math.Max(0, used),
		Unit:             "USD",
		DetectedPlatform: "credit-grants",
		Endpoint:         "/v1/dashboard/billing/credit_grants",
	}, nil
}

func probeOpenRouterCredits(ctx context.Context, client *http.Client, root, key string, extraHeaders map[string]string) (Balance, error) {
	status, body, err := doBalanceGET(ctx, client, root+"/v1/credits", key, extraHeaders, false)
	if err != nil {
		return Balance{}, err
	}
	if status < 200 || status >= 300 {
		return Balance{}, fmt.Errorf("HTTP %d", status)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil || doc == nil {
		return Balance{}, errors.New("invalid JSON")
	}
	target := doc
	if nested, ok := doc["data"].(map[string]any); ok {
		target = nested
	}
	total, hasTotal := anyFloat(target["total_credits"])
	used, hasUsed := anyFloat(target["total_usage"])
	if !hasTotal && !hasUsed {
		return Balance{}, errors.New("not a /v1/credits payload")
	}
	return Balance{
		Remain:           math.Max(0, total-used),
		Total:            math.Max(0, total),
		Used:             math.Max(0, used),
		Unit:             "USD",
		DetectedPlatform: "credits",
		Endpoint:         "/v1/credits",
	}, nil
}

func probeGenericBalance(ctx context.Context, client *http.Client, root, key string, extraHeaders map[string]string) (Balance, error) {
	for _, ep := range []string{"/user/balance", "/balance"} {
		status, body, err := doBalanceGET(ctx, client, root+ep, key, extraHeaders, false)
		if err != nil || status < 200 || status >= 300 {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal(body, &doc); err != nil || doc == nil {
			continue
		}
		// DeepSeek style: {"is_available": true, "balance_infos": [{"currency":"USD","total_balance":"12.34"}]}
		if infos, ok := doc["balance_infos"].([]any); ok && len(infos) > 0 {
			var picked map[string]any
			for _, raw := range infos {
				if m, ok := raw.(map[string]any); ok {
					if picked == nil {
						picked = m
					}
					if cur, _ := m["currency"].(string); strings.EqualFold(cur, "USD") {
						picked = m
						break
					}
				}
			}
			if picked != nil {
				if bal, ok := anyFloat(picked["total_balance"]); ok {
					return Balance{
						Remain:           math.Max(0, bal),
						Unit:             "USD",
						DetectedPlatform: "balance",
						Endpoint:         ep,
					}, nil
				}
			}
		}
		target := doc
		if nested, ok := doc["data"].(map[string]any); ok {
			target = nested
		}
		for _, k := range []string{"remaining", "balance", "total_available", "available"} {
			if val, ok := anyFloat(target[k]); ok {
				b := Balance{
					Remain:           math.Max(0, val),
					Unit:             "USD",
					DetectedPlatform: "balance",
					Endpoint:         ep,
				}
				if tot, ok := anyFloat(target["total"]); ok && tot > 0 {
					b.Total = tot
				} else if tot, ok := anyFloat(target["total_granted"]); ok && tot > 0 {
					b.Total = tot
				}
				if u, ok := anyFloat(target["used"]); ok && u >= 0 {
					b.Used = u
				}
				return b, nil
			}
		}
	}
	return Balance{}, errors.New("generic balance endpoints unavailable")
}

// ApplyBalance stores a fetched USD balance onto a copy of rec. Unlimited keys
// omit "remain" so pool.Account.State keeps them ready instead of no_credit.
func ApplyBalance(rec *accounts.Record, b Balance, now time.Time) *accounts.Record {
	if rec == nil {
		return nil
	}
	next := *rec
	cr := map[string]any{
		"unit":       "USD",
		"updated_at": float64(now.Unix()),
	}
	if b.DetectedPlatform != "" {
		cr["platform"] = b.DetectedPlatform
	}
	if b.Endpoint != "" {
		cr["endpoint"] = b.Endpoint
	}
	if b.Plan != "" {
		cr["plan"] = b.Plan
	}
	if b.Unlimited {
		cr["unlimited"] = true
	} else {
		cr["remain"] = b.Remain // dispatch must not round a small positive balance to zero
		if b.Total > 0 {
			cr["total"] = round4(b.Total)
			cr["size"] = round4(b.Total)
		}
		if b.Used > 0 || b.Total > 0 {
			cr["used"] = round4(b.Used)
		}
	}
	next.Credits = cr
	if b.ExpiresAt > 0 && next.ExpiresAt == 0 {
		next.ExpiresAt = b.ExpiresAt
	}
	return &next
}

func anyFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return 0, false
		}
		return t, true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case json.Number:
		f, err := t.Float64()
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	return 0, false
}

func parseFlexibleUnix(v any) int64 {
	if f, ok := anyFloat(v); ok && f > 0 {
		if f > 1e12 {
			return int64(f / 1000)
		}
		return int64(f)
	}
	if s, ok := v.(string); ok {
		s = strings.TrimSpace(s)
		if s == "" {
			return 0
		}
		for _, layout := range []string{time.RFC3339, time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02"} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.Unix()
			}
		}
	}
	return 0
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}
