package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream"
	"wb2api/internal/upstream/mistral"
	"wb2api/internal/upstream/mistralvibe"
)

func TestVibeQuotaRotationStudioFallbackAndRecovery(t *testing.T) {
	if exec.CommandContext(t.Context(), "node", "-e", "process.exit(parseInt(process.versions.node)>=22?0:1)").Run() != nil {
		t.Skip("needs Node 22+")
	}
	dir := t.TempDir()
	stub, err := filepath.Abs("../../upstream/mistralvibe/testdata/stub.mjs")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOCALAPPDATA", dir)
	t.Setenv("XDG_DATA_HOME", dir)
	t.Setenv("VIBE_ACP_PATH", stub)
	t.Setenv("ACP_TEST_LOG", filepath.Join(dir, "calls"))
	t.Setenv("ACP_TEST_LIMITS", "1,3")
	t.Setenv("WB_ENABLE_ANTHROPIC_MESSAGES", "1")
	defer mistralvibe.Close()
	direct := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		direct++
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["metadata"] != nil || body["model"] != "mistral-medium-latest" || r.Header.Get("Authorization") != "Bearer mstrl_studio_test_key_123456" {
			t.Errorf("wrong direct request: %s %v", r.URL.Path, body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"mistral-medium-latest\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"direct-ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	t.Setenv("WB_MISTRAL_BASE", srv.URL)
	studio := mistral.AdoptKey(&accounts.Record{UID: "ms-direct", Realm: realm.Mistral, Enabled: true, Weight: 1}, "mstrl_studio_test_key_123456", mistral.ScopeStudio, 30)
	recs := []*accounts.Record{studio}
	for _, uid := range []string{"vibe-1", "vibe-2"} {
		recs = append(recs, &accounts.Record{UID: uid, Realm: realm.MistralVibe, AccessToken: uid, Enabled: true, Weight: 1, Credits: map[string]any{"remain": 2.0}})
	}
	p := pool.New(recs)
	var events []UsageEvent
	h := &Handler{Pool: p, Settings: settings.Open(dir), Up: upstream.NewManager(upstream.DefaultTimeouts()), MaxAttempts: 1, OnUsage: func(ev UsageEvent) { events = append(events, ev) }}
	call := func(handler http.Handler, want int, fallback bool) {
		t.Helper()
		n := len(events)
		body := `{"model":"mistral-medium-3.5","messages":[{"role":"user","content":"hi"}],"max_tokens":32}`
		if _, ok := handler.(*Responses); ok {
			body = `{"model":"mistral-medium-3.5","input":"hi"}`
		}
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("X-Realm", realm.MistralVibe)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want || len(events) != n+1 {
			t.Fatalf("HTTP %d want %d; events %d: %s", w.Code, want, len(events)-n, w.Body.String())
		}
		if want != 200 {
			return
		}
		ev := events[n]
		if ev.Mistral == nil || ev.Mistral.Fallback != fallback || ev.Mistral.Realm != p.Get(ev.Account).Realm || ev.Outcome != "completed" {
			t.Fatalf("wrong accounting: %+v route=%+v %s", ev, ev.Mistral, w.Body.String())
		}
		if fallback && (ev.Mistral.Scope != "studio" || ev.Account != studio.UID || !strings.Contains(w.Body.String(), "direct-ok") || w.Header().Get("X-Should-Retry") != "") {
			t.Fatalf("bad fallback %s", w.Body.String())
		}
	}
	call(&Messages{Chat: h}, 200, false)
	if direct != 0 || p.Get("vibe-1").VibeExhausted() == p.Get("vibe-2").VibeExhausted() {
		t.Fatal("first rejection should rotate within ACP")
	}
	call(h, 200, true)
	call(&Messages{Chat: h}, 200, true)
	call(&Responses{Chat: h}, 200, true)
	if err := h.Settings.SetSwitch("vibe_studio_fallback", false); err != nil {
		t.Fatal(err)
	}
	call(h, 429, false)
	if err := h.Settings.SetSwitch("vibe_studio_fallback", true); err != nil {
		t.Fatal(err)
	}
	a := p.Get("vibe-1")
	if err := p.SaveVibeCredits(a, a.Record(), map[string]any{"remain": 3.0}, nil); err != nil {
		t.Fatal(err)
	}
	call(&Messages{Chat: h}, 200, false)
	if direct != 3 || events[len(events)-1].Account != a.UID {
		t.Fatal("did not restore ACP priority")
	}
}

func TestVibeFallbackOnlyOnConfirmedQuota(t *testing.T) {
	a := &accounts.Record{UID: "vibe", Realm: realm.MistralVibe, AccessToken: "abc", Enabled: true, Weight: 1}
	h := &Handler{Pool: pool.New([]*accounts.Record{a})}
	q := &request{}
	acc := h.Pool.Get(a.UID)
	if h.vibeRefused(q, acc, &http.Response{StatusCode: 429, Header: http.Header{"X-Should-Retry": {"false"}}}) || h.allVibeSpent(q) {
		t.Fatal("ordinary rate limit treated as quota")
	}
	if err := h.Pool.SaveVibeCredits(acc, a, map[string]any{"remain": 0.0, "payg": true}, nil); err != nil {
		t.Fatal(err)
	}
	if h.allVibeSpent(q) || !acc.Ready("", time.Now()) {
		t.Fatal("PAYG is still usable")
	}
	if !h.vibeRefused(q, acc, &http.Response{StatusCode: 429, Header: http.Header{"X-Vibe-Quota": {"exhausted"}}}) || !h.allVibeSpent(q) {
		t.Fatal("explicit upstream rejection must override stale PAYG")
	}
	if err := h.Pool.SaveVibeCredits(acc, a, map[string]any{"remain": 1.0}, nil); err == nil || !acc.VibeExhausted() {
		t.Fatal("stale read reopened ACP after a hard refusal")
	}
	q.keyAccounts = []string{"other"}
	if h.allVibeSpent(q) {
		t.Fatal("no eligible ACP account")
	}
}

func TestVibeStudioFallbackGuardsAndNoBounce(t *testing.T) {
	const key = "mstrl_fallback_test_key_123456"
	parent := &accounts.Record{UID: "vibe-test", Realm: realm.MistralVibe, AccessToken: key, Enabled: true, Weight: 1, Credits: map[string]any{"remain": 0.0}}
	direct := mistral.AdoptKey(&accounts.Record{UID: "ms-test", Realm: realm.Mistral, Source: mistral.VibeLinkSource, Enabled: true, Weight: 1}, key, mistral.ScopeStudio, 30)
	direct = mistral.WithMistralFields(direct, func(f map[string]any) { f["vibeUID"] = parent.UID })
	direct = mistral.WithModels(direct, []string{"mistral-medium-latest"}, time.Now())
	h := &Handler{Pool: pool.New([]*accounts.Record{parent, direct})}
	a := h.Pool.Get(direct.UID)
	q := &request{realm: realm.Mistral, model: "mistral-large-4", vibeFallback: true, mistralScope: mistral.ScopeStudio}
	if h.routeAllows(q, a) {
		t.Fatal("model absent from discovered catalogue")
	}
	q.model = "mistral-medium-latest"
	q.keyAccounts = []string{parent.UID}
	if h.routeAllows(q, a) {
		t.Fatal("bypassed account binding")
	}
	q.keyAccounts = nil
	h.Pool.Get(parent.UID).SetEnabled(false)
	if h.routeAllows(q, a) {
		t.Fatal("disabled parent left a usable link")
	}
	h.Pool.Get(parent.UID).SetEnabled(true)
	if !h.routeAllows(q, a) {
		t.Fatal("compatible Studio link unavailable")
	}
	body := []byte(`{"type":"billing_api_budget_exhausted","code":"2303","message":"API budget exhausted."}`)
	res, handled := h.classifyMistral(q, a, 402, body, direct, time.Now())
	if !handled || res.kind != retry || q.mistralScope != mistral.ScopeStudio || pool.MistralScope(a.Record()) != mistral.ScopeStudio || pool.MistralKeyUsable(a.Record()) {
		t.Fatal("exhausted Studio route attempted another wallet")
	}
}
