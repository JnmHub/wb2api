package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"wb2api/internal/gateway/openai"
	"wb2api/internal/mistralsync"
	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
	"wb2api/internal/upstream/mistralvibe"
)

func TestVibeExistingAccountStudioVerification(t *testing.T) {
	requireVibeNode(t)
	const key = "mstrl_vibe_link_test_123456"
	const denied = "mstrl_denied_link_test_123456"
	probes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/vibe/whoami":
			io.WriteString(w, `{"plan_type":"chat"}`)
		case mistral.BudgetPath:
			io.WriteString(w, `{"vibe_budget":{"initial_budget":200,"usage_percentage":50,"currency":"USD"},"api_budget":{"initial_budget":40,"usage_percentage":25,"currency":"EUR"}}`)
		case mistral.SubscriptionPath:
			io.WriteString(w, `{"plan_name":"INDIVIDUAL"}`)
		case mistral.ModelsPath:
			io.WriteString(w, `{"data":[{"id":"mistral-small-latest"}]}`)
		case mistral.ChatPath:
			probes++
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["max_tokens"] != 1.0 || body["metadata"] != nil || r.Method != "POST" {
				t.Errorf("unexpected probe: %v", body)
			}
			if r.Header.Get("Authorization") != "Bearer "+key {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Hi"}}]}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	t.Setenv("VIBE_BRIDGE_CONSOLE", srv.URL)
	t.Setenv("VIBE_BRIDGE_BILLING", srv.URL+"/v1")
	t.Setenv("WB_MISTRAL_BASE", srv.URL)
	defer mistralvibe.Close()
	p := pool.New([]*accounts.Record{
		{UID: "vibe-good", Realm: realm.MistralVibe, AccessToken: key, Enabled: true, Weight: 1},
		{UID: "vibe-denied", Realm: realm.MistralVibe, AccessToken: denied, Enabled: true, Weight: 1},
	})
	saved := map[string]*accounts.Record{}
	for i := 0; i < 2; i++ {
		for _, a := range p.RealmAccounts(realm.MistralVibe) {
			c, err := refreshVibeAccount(t.Context(), p, a, func(r *accounts.Record) error { saved[r.UID] = r; return nil }, mistral.New(nil))
			if err != nil {
				t.Fatal(err)
			}
			other, _ := summarizeCredits(c)["other_budget"].(map[string]any)
			if c["remain"] != 100.0 || other["remain"] != 30.0 || other["unit"] != "EUR" {
				t.Fatalf("wallets: %v", c)
			}
		}
	}
	uid := mistralUID(key)
	if probes != 2 || p.Len() != 3 || p.Get(mistralUID(denied)) != nil || saved[uid] == nil || saved["vibe-good"].Credits["studio_uid"] != uid {
		t.Fatalf("unexpected links: probes=%d pool=%d", probes, p.Len())
	}
	linked := p.Get(uid)
	if linked.Record().AccessToken != key || linked.Record().Source != mistral.VibeLinkSource || mistral.MistralFields(linked.Record())["vibeUID"] != "vibe-good" {
		t.Fatal("missing parent link")
	}
	service := &mistralsync.Service{Pool: p}
	if _, err := service.Balance(t.Context(), linked); err != nil {
		t.Fatal(err)
	}
	vibe, studio := mistral.DualWalletState(linked.Record())
	if pool.MistralScope(linked.Record()) != mistral.ScopeStudio || vibe.LeftUSD != 100 || studio.LeftUSD != 30 {
		t.Fatalf("billing moved linked scope: %+v %+v", vibe, studio)
	}
}

func TestVibeUsageRouteSurvivesAccountRemoval(t *testing.T) {
	route := &openai.MistralRoute{Realm: realm.Mistral, Scope: mistral.ScopeStudio, Fallback: true}
	e := EventFromGateway(openai.UsageEvent{Account: "ms-deleted", Mistral: route}, nil)
	view := map[string]any{}
	addLatencyExtra(view, e.Extra)
	got, _ := view["mistral_route"].(*openai.MistralRoute)
	if e.Realm != realm.Mistral || got == nil || *got != *route {
		t.Fatalf("lost route: %s %v", e.Extra, view)
	}
}
