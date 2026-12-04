package custom

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"wb2api/internal/store/accounts"
)

func TestRootURL(t *testing.T) {
	cases := map[string]string{
		"https://zako.abq.asia":                    "https://zako.abq.asia",
		"https://zako.abq.asia/v1":                 "https://zako.abq.asia",
		"https://zako.abq.asia/v1/chat/completions": "https://zako.abq.asia",
		"https://zako.abq.asia/relay/v1":           "https://zako.abq.asia/relay",
	}
	for in, want := range cases {
		if got := RootURL(in); got != want {
			t.Fatalf("RootURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFetchBalanceSub2APIModes(t *testing.T) {
	t.Run("quota_limited", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/usage" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"mode":      "quota_limited",
				"isValid":   true,
				"remaining": 87.5,
				"unit":      "USD",
				"quota":     map[string]any{"limit": 100.0, "used": 12.5, "remaining": 87.5, "unit": "USD"},
			})
		}))
		defer srv.Close()

		b, err := FetchBalance(context.Background(), srv.Client(), srv.URL+"/v1", "sk-test", PlatformSub2API, nil)
		if err != nil {
			t.Fatalf("FetchBalance: %v", err)
		}
		if b.Remain != 87.5 || b.Total != 100 || b.Used != 12.5 || b.Unit != "USD" || b.DetectedPlatform != PlatformSub2API {
			t.Fatalf("got %+v", b)
		}
	})

	t.Run("wallet_balance", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/usage" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"mode":      "unrestricted",
				"isValid":   true,
				"planName":  "钱包余额",
				"remaining": 15.83,
				"balance":   15.83,
				"unit":      "USD",
				"usage":     map[string]any{"total": map[string]any{"actual_cost": 4.17}},
			})
		}))
		defer srv.Close()

		b, err := FetchBalance(context.Background(), srv.Client(), srv.URL, "sk-test", PlatformAuto, nil)
		if err != nil {
			t.Fatalf("FetchBalance: %v", err)
		}
		if b.Remain != 15.83 || b.Used != 4.17 || b.Total != 20 || b.DetectedPlatform != PlatformSub2API {
			t.Fatalf("got %+v", b)
		}
	})
}

func TestFetchBalanceNewAPITokenAndBillingFallback(t *testing.T) {
	t.Run("missing_balance_and_tiny_topup", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"data":{"object":"token_usage"}}`))
		}))
		defer srv.Close()
		if _, err := probeNewAPIToken(context.Background(), srv.Client(), srv.URL, "test", nil); err == nil {
			t.Fatal("missing token balance interpreted as zero")
		}
		rec := ApplyBalance(&accounts.Record{}, Balance{Remain: 0.000002}, time.Now())
		if rec.Credits["remain"] != 0.000002 {
			t.Fatal("small positive balance rounded to zero")
		}
	})
	t.Run("api_usage_token_finite", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/usage/token" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    true,
				"message": "ok",
				"data": map[string]any{
					"object":          "token_usage",
					"name":            "prod-key",
					"total_granted":   5000000, // $10
					"total_used":      1000000, // $2
					"total_available": 4000000, // $8
					"unlimited_quota": false,
				},
			})
		}))
		defer srv.Close()

		b, err := FetchBalance(context.Background(), srv.Client(), srv.URL, "sk-newapi", PlatformAuto, nil)
		if err != nil {
			t.Fatalf("FetchBalance: %v", err)
		}
		if b.Remain != 8 || b.Used != 2 || b.Total != 10 || b.DetectedPlatform != PlatformNewAPI {
			t.Fatalf("got %+v", b)
		}
	})

	t.Run("api_usage_token_unlimited_without_user_quota", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/usage/token" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": true,
				"data": map[string]any{
					"object":          "token_usage",
					"unlimited_quota": true,
				},
			})
		}))
		defer srv.Close()

		b, err := FetchBalance(context.Background(), srv.Client(), srv.URL, "sk-unlim", PlatformNewAPI, nil)
		if err != nil {
			t.Fatalf("FetchBalance: %v", err)
		}
		if !b.Unlimited || b.DetectedPlatform != PlatformNewAPI {
			t.Fatalf("got %+v", b)
		}
		rec := ApplyBalance(&accounts.Record{UID: "cc-1", Realm: "zako"}, b, time.Now())
		if _, hasRemain := rec.Credits["remain"]; hasRemain {
			t.Fatalf("unlimited balance must not write remain=0: %+v", rec.Credits)
		}
		if rec.Credits["unlimited"] != true {
			t.Fatalf("expected unlimited=true in Credits: %+v", rec.Credits)
		}
	})

	t.Run("billing_subscription_and_usage_fallback", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/dashboard/billing/subscription":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"object":         "billing_subscription",
					"hard_limit_usd": 50.0,
				})
			case "/v1/dashboard/billing/usage":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"object":      "list",
					"total_usage": 1250.0, // $12.50 in cents
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		b, err := FetchBalance(context.Background(), srv.Client(), srv.URL, "sk-oneapi", PlatformAuto, nil)
		if err != nil {
			t.Fatalf("FetchBalance: %v", err)
		}
		if b.Total != 50 || b.Used != 12.5 || b.Remain != 37.5 || b.Unit != "USD" {
			t.Fatalf("got %+v", b)
		}
	})
}

func TestFetchBalanceAutoGenericOpenRouterAndDeepSeek(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credits" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"total_credits": 25.0, "total_usage": 3.5},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	b, err := FetchBalance(context.Background(), srv.Client(), srv.URL, "sk-or", PlatformAuto, nil)
	if err != nil {
		t.Fatalf("FetchBalance: %v", err)
	}
	if b.Remain != 21.5 || b.Total != 25 || b.Used != 3.5 || b.DetectedPlatform != "credits" {
		t.Fatalf("got %+v", b)
	}
}
