package mistral

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"wb2api/internal/store/accounts"
)

func TestClientBudgetAndApplySnapshot(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/billing/budget":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"vibe_budget": map[string]any{
					"usage_percentage": 12.5,
					"initial_budget":   300,
					"currency":         "USD",
					"reset_at":         "2026-12-01T00:00:00Z",
					"payg_enabled":     false,
				},
				"api_budget": map[string]any{
					"usage_percentage": 50.0,
					"initial_budget":   30,
					"currency":         "USD",
					"reset_at":         "2026-12-01T00:00:00Z",
					"payg_enabled":     false,
				},
			})
		case "/v1/billing/subscription":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_name":         "INDIVIDUAL",
				"payg_enabled":      false,
				"vibe_payg_enabled": false,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := &Client{HTTP: srv.Client(), Base: srv.URL}
	rec := AdoptKey(&accounts.Record{UID: "ms-1", Realm: "mistral"}, "mstrl_abcdefghijkl", ScopeVibe, 300)

	plan, err := ProbeBalance(context.Background(), cli, rec)
	if err != nil {
		t.Fatalf("ProbeBalance: %v", err)
	}
	if !plan.HasCredit || plan.Name != "Pro" || plan.CreditUSD != 262.5 {
		t.Fatalf("plan = %+v, want Pro with 262.5 remaining", plan)
	}
	if plan.Budget == nil || plan.Budget.Vibe == nil || plan.Budget.API == nil {
		t.Fatalf("budget details missing: %+v", plan.Budget)
	}

	now := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	updated := ApplyBudgetSnapshot(rec, plan.Budget, now)
	if got := FaceUSDOf(updated); got != 300 {
		t.Fatalf("FaceUSDOf = %v, want 300", got)
	}
	if got := ReadUsage(updated).SpentUSD; got != 37.5 {
		t.Fatalf("SpentUSD = %v, want 37.5", got)
	}
	if left, ok := RemainingUSD(updated); !ok || left != 262.5 {
		t.Fatalf("RemainingUSD = (%v, %v), want (262.5, true)", left, ok)
	}

	// Switching scope to studio should immediately pick up official api_budget ($15 left / $30).
	switched := WithMistralFields(updated, func(fields map[string]any) {
		fields["scope"] = ScopeStudio
		if !SyncScopeFromOfficial(fields, ScopeStudio) {
			t.Fatal("expected SyncScopeFromOfficial to succeed for studio")
		}
	})
	if got := FaceUSDOf(switched); got != 30 {
		t.Fatalf("switched FaceUSDOf = %v, want 30", got)
	}
	if left, ok := RemainingUSD(switched); !ok || left != 15 {
		t.Fatalf("switched RemainingUSD = (%v, %v), want (15, true)", left, ok)
	}
}

func TestClientBudget403IsNonFatal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"detail":"missing see_org_inference_usage"}`))
	}))
	defer srv.Close()

	cli := &Client{HTTP: srv.Client(), Base: srv.URL}
	_, err := cli.Budget(context.Background(), "mstrl_abcdefghijkl")
	if !errors.Is(err, ErrBillingForbidden) {
		t.Fatalf("err = %v, want ErrBillingForbidden", err)
	}
	if errors.Is(err, ErrKeyRejected) {
		t.Fatal("HTTP 403 on billing/budget must NOT be classified as ErrKeyRejected")
	}
}
