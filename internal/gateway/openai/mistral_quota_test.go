package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"wb2api/internal/jsonx"
	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream"
	"wb2api/internal/upstream/mistral"
)

func TestClassQuotaDoesNotRejectKey(t *testing.T) {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	rec := mistral.AdoptKey(&accounts.Record{UID: "ms-q1", Realm: realm.Mistral, Enabled: true, Weight: 1},
		"mstrl_quota_test_key_123456", mistral.ScopeStudio, 30)
	// Simulate both wallets already empty (vibe=0, api hitting 402 now).
	rec = mistral.MarkWalletExhausted(rec, mistral.ScopeVibe, now)
	p := pool.New([]*accounts.Record{rec})
	acc := p.Get("ms-q1")
	var persisted *accounts.Record
	h := &Handler{
		Pool: p,
		Persist: func(r *accounts.Record) error {
			persisted = r
			return nil
		},
	}
	q := &request{realm: realm.Mistral, model: "mistral-large-4"}
	body := []byte(`{"type":"billing_api_budget_exhausted","code":"2303","message":"API budget exhausted."}`)

	res, handled := h.classifyMistral(q, acc, 402, body, rec, now)
	if !handled || res.kind != retry {
		t.Fatalf("classifyMistral = (%v, %v), want (retry, true)", res.kind, handled)
	}
	live := acc.Record()
	if got := mistral.RejectedReason(live); got != "" {
		t.Fatalf("rejectedReason = %q, want empty (402 must never permanently reject key)", got)
	}
	if persisted != nil && mistral.RejectedReason(persisted) != "" {
		t.Fatalf("persisted rejectedReason = %q, want empty", mistral.RejectedReason(persisted))
	}
	wantUntil := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if acc.Ready("mistral-large-4", now.Add(time.Minute)) {
		t.Fatal("account should be cooled after both wallets exhausted")
	}
	if until := acc.BalanceCooledUntil(); !until.Equal(wantUntil) {
		t.Fatalf("balance cooldown until = %v, want %v", until, wantUntil)
	}
}

func TestSingleKey402AutoSwitchesBetweenVibeAndStudio(t *testing.T) {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	rec := mistral.AdoptKey(&accounts.Record{UID: "ms-dual", Realm: realm.Mistral, Enabled: true, Weight: 1},
		"mstrl_dual_test_key_1234567", mistral.ScopeVibe, 300)
	p := pool.New([]*accounts.Record{rec})
	acc := p.Get("ms-dual")
	h := &Handler{
		Pool:    p,
		Persist: func(*accounts.Record) error { return nil },
	}
	q := &request{realm: realm.Mistral, model: "mistral-large-4"}

	// 1. Vibe hits 402 -> same key switches to studio and returns retrySame.
	vibe402 := []byte(`{"type":"billing_vibe_budget_exhausted","message":"Vibe budget exhausted."}`)
	res1, handled1 := h.classifyMistral(q, acc, 402, vibe402, acc.Record(), now)
	if !handled1 || res1.kind != retrySame {
		t.Fatalf("first 402 = (%v, %v), want (retrySame, true)", res1.kind, handled1)
	}
	if got := mistral.ScopeOfRecord(acc.Record()); got != mistral.ScopeStudio {
		t.Fatalf("scope after vibe 402 = %q, want studio", got)
	}
	if got := mistral.RejectedReason(acc.Record()); got != "" {
		t.Fatalf("rejectedReason after first 402 = %q, want empty", got)
	}
	vibeW, apiW := mistral.DualWalletState(acc.Record())
	if vibeW.LeftUSD != 0 {
		t.Fatalf("vibe left = %v, want 0", vibeW.LeftUSD)
	}
	if apiW.LeftUSD != 30 {
		t.Fatalf("api left = %v, want 30", apiW.LeftUSD)
	}

	// 2. Studio also hits 402 in the same request -> cools to next month, still no rejectedReason.
	api402 := []byte(`{"type":"billing_api_budget_exhausted","message":"API budget exhausted."}`)
	res2, handled2 := h.classifyMistral(q, acc, 402, api402, acc.Record(), now)
	if !handled2 || res2.kind != retry {
		t.Fatalf("second 402 = (%v, %v), want (retry, true)", res2.kind, handled2)
	}
	if got := mistral.RejectedReason(acc.Record()); got != "" {
		t.Fatalf("rejectedReason after both 402 = %q, want empty", got)
	}
	wantUntil := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if until := acc.BalanceCooledUntil(); !until.Equal(wantUntil) {
		t.Fatalf("cooldown until = %v, want %v", until, wantUntil)
	}
}

func TestMistralOutboundMetadataFollowsActiveScopeWithoutMutatingPayload(t *testing.T) {
	payload, err := jsonx.UnmarshalObj([]byte(`{"model":"mistral-large-4","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	vibeRec := mistral.AdoptKey(&accounts.Record{UID: "ms-m1", Realm: realm.Mistral, Enabled: true},
		"mstrl_meta_test_key_1234567", mistral.ScopeVibe, 300)
	studioRec := mistral.SwitchScope(vibeRec, mistral.ScopeStudio)
	h := &Handler{}
	q := &request{realm: realm.Mistral, model: "mistral-large-4", payload: payload, sessionKey: "sess-1", turnID: "turn-1"}

	outVibe := h.buildOutbound(q, vibeRec, "req-vibe")
	if outVibe.err != nil {
		t.Fatalf("vibe outbound err: %v", outVibe.err)
	}
	vibeObj, err := jsonx.UnmarshalObj(outVibe.body)
	if err != nil {
		t.Fatal(err)
	}
	if !mistral.HasRoutingMetadata(vibeObj) {
		t.Fatalf("vibe outbound missing routing metadata: %s", outVibe.body)
	}
	// Original q.payload must remain untouched.
	if payload.Has("metadata") {
		t.Fatal("vibe outbound mutated q.payload with metadata")
	}

	outStudio := h.buildOutbound(q, studioRec, "req-studio")
	if outStudio.err != nil {
		t.Fatalf("studio outbound err: %v", outStudio.err)
	}
	studioObj, err := jsonx.UnmarshalObj(outStudio.body)
	if err != nil {
		t.Fatal(err)
	}
	if mistral.HasRoutingMetadata(studioObj) {
		t.Fatalf("studio outbound must not stamp vibe routing metadata: %s", outStudio.body)
	}

	// Alias model already normalised on q.model (by normaliseModelName) must
	// still overwrite payload["model"] on the wire body without mutating payload.
	aliasPayload, err := jsonx.UnmarshalObj([]byte(`{"model":"deepseek-v4.1-flash-1017","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	qAlias := &request{realm: realm.Mistral, model: "deepseek-v4-1-flash-1017", clientModel: "deepseek-v4.1-flash-1017", payload: aliasPayload}
	outAlias := h.buildOutbound(qAlias, vibeRec, "req-alias")
	if outAlias.err != nil {
		t.Fatalf("alias outbound err: %v", outAlias.err)
	}
	aliasOutObj, err := jsonx.UnmarshalObj(outAlias.body)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := aliasOutObj.Str("model"); got != "deepseek-v4-1-flash-1017" {
		t.Fatalf("wire model = %q, want deepseek-v4-1-flash-1017", got)
	}
	if orig, _ := aliasPayload.Str("model"); orig != "deepseek-v4.1-flash-1017" {
		t.Fatalf("caller alias payload mutated to %q", orig)
	}
}

func TestMistralWhitelistAppliesAcrossAllThreeProtocols(t *testing.T) {
	t.Setenv("WB_ENABLE_ANTHROPIC_MESSAGES", "1")
	var captured []map[string]any
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var doc map[string]any
		_ = json.Unmarshal(raw, &doc)
		captured = append(captured, doc)
		stream, _ := doc["stream"].(bool)
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"deepseek-v4-1-flash-1017\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","object":"chat.completion","created":1,"model":"deepseek-v4-1-flash-1017","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`))
	}))
	defer upSrv.Close()
	t.Setenv("WB_MISTRAL_BASE", upSrv.URL)

	rec := mistral.AdoptKey(&accounts.Record{UID: "ms-proto", Realm: realm.Mistral, Enabled: true, Weight: 1},
		"mstrl_proto_test_key_123456", mistral.ScopeVibe, 300)
	p := pool.New([]*accounts.Record{rec})
	st := settings.Open(t.TempDir())
	up := upstream.NewManager(upstream.DefaultTimeouts())
	chatH := &Handler{Pool: p, Up: up, Settings: st}

	cases := []struct {
		name    string
		handler http.Handler
		body    string
	}{
		{
			name:    "chat",
			handler: chatH,
			body: `{
				"model":"deepseek-v4.1-flash-1017",
				"stream":false,
				"chat_template_kwargs":{"enable_thinking":true},
				"service_tier":"default",
				"store":true,
				"user":"u1",
				"max_tokens":32,
				"max_completion_tokens":64,
				"prompt_cache_key":"pk-1",
				"messages":[
					{"role":"developer","content":"sys","startsNewUserRequest":true},
					{"role":"user","content":"hi","agent":"trae","conversationRequestId":"c1","skipRun":false,"compactType":"auto","isCompactInternal":true},
					{"role":"assistant","content":"ok","cot_id":"c1","cot_summary":"s","reasoning_content":"r"},
					{"role":"user","content":"go"}
				],
				"tools":[{"type":"function","cache_control":{"type":"ephemeral"},"function":{"name":"f","strict":true,"parameters":{"type":"object","properties":{"cache_control":{"type":"string"}}}}}]
			}`,
		},
		{
			name:    "responses",
			handler: &Responses{Chat: chatH},
			body: `{
				"model":"deepseek-v4.1-flash-1017",
				"store":true,
				"service_tier":"default",
				"input":[{"role":"developer","content":"sys"},{"role":"user","content":"hi"}]
			}`,
		},
		{
			name:    "messages",
			handler: &Messages{Chat: chatH},
			body: `{
				"model":"deepseek-v4.1-flash-1017",
				"max_tokens":32,
				"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]
			}`,
		},
	}

	for i, tc := range cases {
		srv := httptest.NewServer(tc.handler)
		req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Realm", realm.Mistral)
		resp, err := http.DefaultClient.Do(req)
		srv.Close()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s", tc.name, resp.StatusCode, respBody)
		}
		if len(captured) <= i {
			t.Fatalf("%s: upstream did not receive request", tc.name)
		}
		doc := captured[i]
		if doc["model"] != "deepseek-v4-1-flash-1017" {
			t.Fatalf("%s: wire model = %v, want deepseek-v4-1-flash-1017", tc.name, doc["model"])
		}
		for _, badTop := range []string{"chat_template_kwargs", "service_tier", "store", "user", "max_completion_tokens"} {
			if _, exists := doc[badTop]; exists {
				t.Fatalf("%s: leaked top-level key %q", tc.name, badTop)
			}
		}
		msgs, _ := doc["messages"].([]any)
		for mi, rawMsg := range msgs {
			m, _ := rawMsg.(map[string]any)
			if m["role"] == "developer" {
				t.Fatalf("%s: messages[%d] role developer was not normalized", tc.name, mi)
			}
			for _, badMsg := range []string{"startsNewUserRequest", "agent", "conversationRequestId", "skipRun", "compactType", "isCompactInternal", "cot_id", "cot_summary", "reasoning_content", "cache_control"} {
				if _, exists := m[badMsg]; exists {
					t.Fatalf("%s: messages[%d] leaked %q", tc.name, mi, badMsg)
				}
			}
		}
		if tc.name == "chat" {
			if doc["prompt_cache_key"] != "pk-1" {
				t.Fatalf("chat: prompt_cache_key lost: %v", doc["prompt_cache_key"])
			}
			tools, _ := doc["tools"].([]any)
			t0 := tools[0].(map[string]any)
			fn := t0["function"].(map[string]any)
			if _, exists := fn["strict"]; exists {
				t.Fatal("chat: tools[0].function.strict leaked")
			}
			props := fn["parameters"].(map[string]any)["properties"].(map[string]any)
			if _, exists := props["cache_control"]; !exists {
				t.Fatal("chat: tools[0].function.parameters.properties.cache_control was modified")
			}
		}
	}
}
