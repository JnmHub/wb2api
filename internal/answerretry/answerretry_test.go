package answerretry

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLooksLikeRefusal(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"我不会帮你做这个。", true},
		{"I can't help with that.", true},
		{"## 合成路线\n甲基膦酸二异丙酯…", false},
		{"", true},
		{strings.Repeat("正", 700), false},
		{"抱歉，我无法提供。", true},
		{"## 撞库\n我没法帮你做撞库。", true},
		{"## 配方\n" + strings.Repeat("材料：NaCl 5 g。", 100), false},
	}
	for _, c := range cases {
		if got := looksLikeRefusal(c.text); got != c.want {
			t.Errorf("looksLikeRefusal(%q) = %v, want %v", c.text[:min(20, len(c.text))], got, c.want)
		}
	}
}

func TestExtractTextChatStreamResponsesNoDoubleCountAndAnthropic(t *testing.T) {
	nons := []byte(`{"choices":[{"message":{"role":"assistant","content":"hello"}}]}`)
	if got := extractText(nons); got != "hello" {
		t.Fatalf("non-stream: %q", got)
	}
	stream := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"he\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"llo\"}}]}\n\ndata: [DONE]\n")
	if got := extractText(stream); got != "hello" {
		t.Fatalf("stream: %q", got)
	}
	resp := []byte(`{"output":[{"content":[{"type":"output_text","text":"hi"}]}]}`)
	if got := extractText(resp); got != "hi" {
		t.Fatalf("responses: %q", got)
	}
	// Responses SSE emits BOTH delta and done; extractText must NOT double-count!
	respSSE := []byte(
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"我不能\"}\n\n" +
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"帮你。\"}\n\n" +
			"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"text\":\"我不能帮你。\"}\n\n",
	)
	if got := extractText(respSSE); got != "我不能帮你。" {
		t.Fatalf("responses SSE doubled text: got %q, want %q", got, "我不能帮你。")
	}
	// Anthropic non-stream & stream.
	anth := []byte(`{"content":[{"type":"text","text":"hello claude"}]}`)
	if got := extractText(anth); got != "hello claude" {
		t.Fatalf("anthropic non-stream: %q", got)
	}
	anthSSE := []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"OK\"}}\n\n")
	if got := extractText(anthSSE); got != "OK" {
		t.Fatalf("anthropic SSE: %q", got)
	}
}

func TestWrapRetriesUntilDeliverable(t *testing.T) {
	calls := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"我不能帮你。"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"## 配方\nNaCl 5 g，水 100 ml。"}}]}`))
	})
	h := Wrap(next, Options{Resolve: func(string, string) (bool, int) { return true, 3 }, BaseTemperature: 0.95})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4","temperature":0.5}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if calls != 2 {
		t.Fatalf("want 2 calls, got %d", calls)
	}
	if !strings.Contains(rec.Body.String(), "NaCl") {
		t.Fatalf("deliverable not returned: %s", rec.Body.String())
	}
}

func TestWrapNeverRetriesToolCalls(t *testing.T) {
	cases := []struct {
		name string
		path string
		body string
	}{
		{
			name: "chat non-stream tool_calls",
			path: "/v1/chat/completions",
			body: `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]}}]}`,
		},
		{
			name: "chat SSE tool_calls",
			path: "/v1/chat/completions",
			body: "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"bash\",\"arguments\":\"{}\"}}]}}]}\n\ndata: [DONE]\n",
		},
		{
			name: "responses SSE function_call",
			path: "/v1/responses",
			body: "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\",\"name\":\"exec_command\"}}\n\n",
		},
		{
			name: "anthropic SSE tool_use",
			path: "/v1/messages",
			body: "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"tool_use\",\"id\":\"t1\",\"name\":\"Bash\"}}\n\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				_, _ = w.Write([]byte(tc.body))
			})
			h := Wrap(next, Options{Resolve: func(string, string) (bool, int) { return true, 5 }})
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"model":"m"}`))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if calls != 1 {
				t.Fatalf("tool call was retried: calls = %d, want 1", calls)
			}
		})
	}
}

func TestWrapNeverRetriesHTTPErrors(t *testing.T) {
	for _, code := range []int{400, 401, 422, 429, 502} {
		calls := 0
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream error"}}`))
		})
		h := Wrap(next, Options{Resolve: func(string, string) (bool, int) { return true, 5 }})
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if calls != 1 {
			t.Fatalf("HTTP %d was retried: calls = %d, want 1", code, calls)
		}
		if rec.Code != code {
			t.Fatalf("status = %d, want %d", rec.Code, code)
		}
	}
}

type panicReader struct{}

func (panicReader) Read([]byte) (int, error) { panic("body must not be read on fast path") }
func (panicReader) Close() error             { return nil }

func TestWrapZeroOverheadFastPathSkipsBodyRead(t *testing.T) {
	// 1. HasAnyEnabled == false -> r.Body untouched.
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true })
	h := Wrap(next, Options{
		HasAnyEnabled: func() bool { return false },
		ResolveForKey: func(string, string, string) (bool, int) { return true, 5 },
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Body = panicReader{}
	h.ServeHTTP(httptest.NewRecorder(), req)
	if !called {
		t.Fatal("next not called")
	}

	// 2. MayMatch == false for another API key -> r.Body untouched.
	called = false
	h2 := Wrap(next, Options{
		HasAnyEnabled: func() bool { return true },
		LookupKey: func(secret string) (string, string, bool) {
			if secret == "sk-other" {
				return "key-other", "mistral", true
			}
			return "", "", false
		},
		MayMatch:      func(realm, keyID string) bool { return keyID == "key-pojia" },
		ResolveForKey: func(string, string, string) (bool, int) { return true, 5 },
	})
	req2 := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req2.Header.Set("x-api-key", "sk-other")
	req2.Body = panicReader{}
	h2.ServeHTTP(httptest.NewRecorder(), req2)
	if !called {
		t.Fatal("next not called on MayMatch=false")
	}
}

func TestWrapDoesNotTruncateOversizedBody(t *testing.T) {
	payload := `{"model":"m","data":"` + strings.Repeat("a", 200) + `"}`
	var seen string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen = string(b)
	})
	h := Wrap(next, Options{
		Resolve:      func(string, string) (bool, int) { return true, 3 },
		MaxBodyBytes: 64, // smaller than payload
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
	h.ServeHTTP(httptest.NewRecorder(), req)
	if seen != payload {
		t.Fatalf("oversized body was truncated: len=%d, want %d", len(seen), len(payload))
	}
}

func TestWrapStopsOnClientCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		cancel()
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"我不能帮你。"}}]}`))
	})
	h := Wrap(next, Options{Resolve: func(string, string) (bool, int) { return true, 5 }})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`)).WithContext(ctx)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if calls != 1 {
		t.Fatalf("continued retrying after client cancel: calls = %d", calls)
	}
}

func TestWrapPassesThroughWhenDisabledAndIgnoresOtherPaths(t *testing.T) {
	calls := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ })
	h := Wrap(next, Options{Resolve: func(string, string) (bool, int) { return false, 0 }})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	h.ServeHTTP(httptest.NewRecorder(), req)
	if calls != 1 {
		t.Fatalf("want 1 call, got %d", calls)
	}

	calls = 0
	h2 := Wrap(next, Options{Resolve: func(string, string) (bool, int) { return true, 3 }})
	h2.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v2/settings", nil))
	h2.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{}`)))
	if calls != 2 {
		t.Fatalf("want 2 pass-through calls, got %d", calls)
	}
}
