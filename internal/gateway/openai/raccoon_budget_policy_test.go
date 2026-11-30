package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"wb2api/internal/pool"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/raccoon"
)

func TestRaccoonDeepSeekBudgetPolicyOnGateway(t *testing.T) {
	var mu sync.Mutex
	var captured []map[string]any

	e := newEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Errorf("decode outbound body: %v", err)
		}
		mu.Lock()
		captured = append(captured, m)
		mu.Unlock()
		sseUpstream("正常")(w, r)
	}), 0, `{"enable_anthropic_messages":true}`)
	e.h.Pool = pool.New([]*accounts.Record{
		raccoonAccount("rc-budget", raccoon.ProbeModel),
	})
	headers := map[string]string{"X-Realm": "raccoon"}

	// 1. Default policy raises small max_tokens=4200 to 32768 and adds reasoning_effort=low.
	resp := e.post(t, `{"model":"sn-deepseek-v4-1-flash-1017","stream":false,"max_tokens":4200,"messages":[{"role":"user","content":"hi"}]}`, headers)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat status = %d, want 200", resp.StatusCode)
	}

	// 2. Explicit reasoning_effort=high is preserved while max_tokens is still raised.
	resp = e.post(t, `{"model":"sn-deepseek-v4-1-flash-1017","stream":false,"max_tokens":4200,"reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`, headers)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat high status = %d, want 200", resp.StatusCode)
	}

	// 3. Messages endpoint also shares buildOutbound and receives the same budget floor.
	msgSrv := httptest.NewServer(&Messages{Chat: e.h})
	defer msgSrv.Close()
	resp = postJSON(t, msgSrv.URL, `{"model":"sn-deepseek-v4-1-flash-1017","max_tokens":1500,"messages":[{"role":"user","content":"hi"}]}`, headers)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("messages status = %d, want 200", resp.StatusCode)
	}

	// 4. Hot-disabling via Settings restores original max_tokens=4200 and omits reasoning_effort.
	if _, err := e.h.Settings.SetUpstream(map[string]any{
		"raccoon_deepseek_min_max_tokens":     0,
		"raccoon_deepseek_default_low_effort": false,
	}); err != nil {
		t.Fatalf("SetUpstream disable: %v", err)
	}
	resp = e.post(t, `{"model":"sn-deepseek-v4-1-flash-1017","stream":false,"max_tokens":4200,"messages":[{"role":"user","content":"hi"}]}`, headers)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat disabled status = %d, want 200", resp.StatusCode)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 4 {
		t.Fatalf("captured %d requests, want 4", len(captured))
	}
	if captured[0]["max_tokens"] != float64(32768) || captured[0]["reasoning_effort"] != "low" {
		t.Fatalf("case 1 outbound = %v, want max_tokens=32768 reasoning_effort=low", captured[0])
	}
	if captured[1]["max_tokens"] != float64(32768) || captured[1]["reasoning_effort"] != "high" {
		t.Fatalf("case 2 outbound = %v, want max_tokens=32768 reasoning_effort=high", captured[1])
	}
	if captured[2]["max_tokens"] != float64(32768) || captured[2]["reasoning_effort"] != "low" {
		t.Fatalf("case 3 (messages) outbound = %v, want max_tokens=32768 reasoning_effort=low", captured[2])
	}
	if captured[3]["max_tokens"] != float64(4200) {
		t.Fatalf("case 4 (disabled) max_tokens = %v, want 4200", captured[3]["max_tokens"])
	}
	if _, exists := captured[3]["reasoning_effort"]; exists {
		t.Fatalf("case 4 (disabled) should not inject reasoning_effort, got %v", captured[3]["reasoning_effort"])
	}
}
