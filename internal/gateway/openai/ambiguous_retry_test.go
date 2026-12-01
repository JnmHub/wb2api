package openai

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream"
	"wb2api/internal/upstream/mistral"
)

// Ambiguous transport failures (e.g. peer closing the socket after reading a
// POST) must flow through transient retry/failover rather than hard-aborting
// with "outcome unknown / did not replay", and when retries are exhausted must
// return a plain 502 so downstream gateways (e.g. Sub2API) can fail over to a
// backup channel.
func TestAmbiguousRetryAllowsTransientFailoverAndReturnsPlain502(t *testing.T) {
	t.Setenv("WB_ENABLE_ANTHROPIC_MESSAGES", "1")
	const model = "deepseek-v4.1-flash"
	for _, protocol := range []string{"chat", "responses", "messages"} {
		for _, stream := range []bool{false, true} {
			name := fmt.Sprintf("%s/stream=%t", protocol, stream)
			t.Run(name, func(t *testing.T) {
				var calls atomic.Int32
				up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer r.Body.Close()
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("upstream did not consume POST: %v", err)
						return
					}
					if r.Method != http.MethodPost || len(body) == 0 {
						t.Errorf("expected complete nonempty POST, got %s %q", r.Method, body)
					}
					calls.Add(1)
					c, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Errorf("hijack upstream: %v", err)
						return
					}
					c.Close() // entire POST consumed, no response headers sent
				})
				e := newEnv(t, up, 2, `{"free_model_credit_fallback":false,"auto_switch_product":false}`)
				e.h.MaxAttempts = 2
				var handler http.Handler = e.h
				body := fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":"private-prompt"}]}`, model, stream)
				if protocol == "responses" {
					handler = &Responses{Chat: e.h}
					body = fmt.Sprintf(`{"model":%q,"stream":%t,"input":"private-prompt"}`, model, stream)
				} else if protocol == "messages" {
					handler = &Messages{Chat: e.h}
					body = fmt.Sprintf(`{"model":%q,"stream":%t,"max_tokens":10,"messages":[{"role":"user","content":"private-prompt"}]}`, model, stream)
				}
				srv := httptest.NewServer(handler)
				defer srv.Close()
				client := &http.Client{Timeout: 10 * time.Second}
				resp, err := client.Post(srv.URL, "application/json", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				got, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				text := string(got)
				if resp.StatusCode != http.StatusBadGateway {
					t.Fatalf("status=%d want 502 body=%s", resp.StatusCode, text)
				}
				if !strings.Contains(text, "upstream unreachable") {
					t.Fatalf("expected ordinary 502 wording, got: %s", text)
				}
				for _, forbidden := range []string{"outcome unknown", "did not replay", "upstream_outcome_unknown"} {
					if strings.Contains(strings.ToLower(text), forbidden) {
						t.Fatalf("forbidden non-retryable marker %q in 502 body: %s", forbidden, text)
					}
				}
				assertNoPrivateError(t, text)
				if strings.Contains(text, "127.0.0.1") || strings.Contains(text, "unexpected EOF") || strings.Contains(text, "wsarecv") {
					t.Fatalf("transport detail exposed: %s", text)
				}
				if protocol == "messages" && !strings.Contains(text, `"type":"error"`) {
					t.Fatalf("Anthropic error envelope lost: %s", text)
				}
				if calls.Load() < 2 {
					t.Fatalf("expected transient retry across accounts, got only %d call(s)", calls.Load())
				}
				ev := e.event(t)
				if ev.Outcome != "failed" || ev.Status != http.StatusBadGateway || ev.Account == "" || ev.Model != model || ev.Stream != stream {
					t.Fatalf("wrong terminal usage emission: %+v", ev)
				}
				select {
				case extra := <-e.events:
					t.Fatalf("duplicate usage emission: %+v", extra)
				default:
				}
			})
		}
	}
}

func TestUpstreamTimeoutRetriesAtMostOnceAndReturnsPlain502(t *testing.T) {
	var calls atomic.Int32
	unblock := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(unblock)
		up.Close()
	}()

	recs := []*accounts.Record{
		mistral.AdoptKey(&accounts.Record{UID: "ms-to-1", Realm: realm.Mistral, Enabled: true, Weight: 1}, "mstrl_timeout_key_11111111", mistral.ScopeVibe, 300),
		mistral.AdoptKey(&accounts.Record{UID: "ms-to-2", Realm: realm.Mistral, Enabled: true, Weight: 1}, "mstrl_timeout_key_22222222", mistral.ScopeVibe, 300),
		mistral.AdoptKey(&accounts.Record{UID: "ms-to-3", Realm: realm.Mistral, Enabled: true, Weight: 1}, "mstrl_timeout_key_33333333", mistral.ScopeVibe, 300),
	}
	p := pool.New(recs)
	st := settings.Open(t.TempDir())
	upMgr := upstream.NewManager(upstream.Timeouts{
		Dial:           2 * time.Second,
		TLS:            2 * time.Second,
		ResponseHeader: 60 * time.Millisecond,
		Idle:           time.Second,
	})
	defer upMgr.CloseIdle()

	// Override HeaderTimeout on Wire directly by leaving settings at 0? Settings
	// defaults to 120s, so simulate a fast timeout via a custom transport timeout
	// by setting settings header_timeout_seconds=1? Even faster: cancel via
	// small HeaderTimeout when settings is nil or use Wire directly via short
	// timeout test with 1s? Wait: 2x 1s is only 2s and exercises the real
	// Settings.UpstreamConfig().HeaderTimeout path!
	if _, err := st.SetUpstream(map[string]any{"header_timeout_seconds": 1}); err != nil {
		t.Fatal(err)
	}
	h := &Handler{
		Pool:             p,
		Settings:         st,
		Up:               upMgr,
		UpstreamOverride: up.URL,
		MaxAttempts:      5,
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"mistral-small-latest","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Realm", realm.Mistral)
	rw := httptest.NewRecorder()
	h.ServeHTTP(rw, req)

	if rw.Code != http.StatusBadGateway {
		t.Fatalf("status=%d want 502 body=%s", rw.Code, rw.Body.String())
	}
	body := rw.Body.String()
	if !strings.Contains(body, "upstream unreachable") {
		t.Fatalf("expected plain 502 wording, got: %s", body)
	}
	for _, forbidden := range []string{"outcome unknown", "did not replay", "upstream_outcome_unknown"} {
		if strings.Contains(strings.ToLower(body), forbidden) {
			t.Fatalf("forbidden marker %q in 502 body: %s", forbidden, body)
		}
	}
	// Initial attempt + at most 1 timeout retry = 2 calls total (never 5).
	if got := calls.Load(); got != 2 {
		t.Fatalf("upstream calls = %d, want 2 (1 initial + 1 timeout retry)", got)
	}
	// Transient timeout path must not slap accounts with the fallback 60s cooldown.
	now := time.Now()
	for _, a := range p.RealmAccounts(realm.Mistral) {
		if !a.Ready("mistral-small-latest", now) {
			t.Fatalf("account %s unexpectedly cooled after transient timeout: %s", a.UID, a.UnavailableReason("mistral-small-latest", now))
		}
	}
}
