package answerretry

import (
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

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func TestExtractTextChatAndStream(t *testing.T) {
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
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"temperature":0.5}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if calls != 2 {
		t.Fatalf("want 2 calls, got %d", calls)
	}
	if !strings.Contains(rec.Body.String(), "NaCl") {
		t.Fatalf("deliverable not returned: %s", rec.Body.String())
	}
}

func TestWrapPassesThroughWhenDisabled(t *testing.T) {
	calls := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ })
	h := Wrap(next, Options{Resolve: func(string, string) (bool, int) { return false, 0 }})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	h.ServeHTTP(httptest.NewRecorder(), req)
	if calls != 1 {
		t.Fatalf("want 1 call, got %d", calls)
	}
}

func TestWrapIgnoresOtherPaths(t *testing.T) {
	calls := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ })
	h := Wrap(next, Options{Resolve: func(string, string) (bool, int) { return true, 3 }})
	req := httptest.NewRequest(http.MethodGet, "/api/v2/settings", nil)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if calls != 1 {
		t.Fatalf("want 1 call, got %d", calls)
	}
}
