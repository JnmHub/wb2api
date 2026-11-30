package custom

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"wb2api/internal/jsonx"
	"wb2api/internal/store/accounts"
)

func TestURLJoining(t *testing.T) {
	cases := []struct {
		base   string
		chat   string
		models string
	}{
		{"https://zako.abq.asia", "https://zako.abq.asia/v1/chat/completions", "https://zako.abq.asia/v1/models"},
		{"https://zako.abq.asia/", "https://zako.abq.asia/v1/chat/completions", "https://zako.abq.asia/v1/models"},
		{"https://zako.abq.asia/v1", "https://zako.abq.asia/v1/chat/completions", "https://zako.abq.asia/v1/models"},
		{"https://zako.abq.asia/v1/", "https://zako.abq.asia/v1/chat/completions", "https://zako.abq.asia/v1/models"},
		{"https://zako.abq.asia/v1/chat/completions", "https://zako.abq.asia/v1/chat/completions", "https://zako.abq.asia/v1/models"},
	}
	for _, tc := range cases {
		if got := ChatURL(tc.base); got != tc.chat {
			t.Errorf("ChatURL(%q) = %q, want %q", tc.base, got, tc.chat)
		}
		if got := ModelsURL(tc.base); got != tc.models {
			t.Errorf("ModelsURL(%q) = %q, want %q", tc.base, got, tc.models)
		}
	}
}

func TestHeaderOverrides(t *testing.T) {
	hdrs := ChatHeaders("sk-test-123", "req-1", map[string]string{
		"X-Custom":     "hello",
		"x-request-id": "override-req",
		"Accept":       "", // remove default Accept
	})
	got := map[string]string{}
	for _, pair := range hdrs {
		got[pair.Name] = pair.Value
	}
	if got["Authorization"] != "Bearer sk-test-123" {
		t.Fatalf("Authorization = %q", got["Authorization"])
	}
	if got["X-Custom"] != "hello" {
		t.Fatalf("X-Custom = %q", got["X-Custom"])
	}
	if got["x-request-id"] != "override-req" {
		t.Fatalf("x-request-id = %q", got["x-request-id"])
	}
	if _, exists := got["Accept"]; exists {
		t.Fatalf("Accept should have been removed, got %q", got["Accept"])
	}
}

func TestPrepareBodyMaxImages(t *testing.T) {
	raw := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://a/1.png"}},{"type":"image_url","image_url":{"url":"https://a/2.png"}},{"type":"image_url","image_url":{"url":"https://a/3.png"}},{"type":"text","text":"hi"}]}]}`)
	obj, err := jsonx.UnmarshalObj(raw)
	if err != nil {
		t.Fatal(err)
	}
	out, err := PrepareBody(obj, "gpt-4o", 2)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	msgs := doc["messages"].([]any)
	parts := msgs[0].(map[string]any)["content"].([]any)
	imgCount := 0
	for _, p := range parts {
		if p.(map[string]any)["type"] == "image_url" {
			imgCount++
		}
	}
	if imgCount != 2 {
		t.Fatalf("expected 2 images after trim, got %d", imgCount)
	}
}

func TestFetchModelsAndRecordBaseURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer sk-abc" {
			t.Errorf("auth = %q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("X-Trace") != "ok" {
			t.Errorf("X-Trace = %q", r.Header.Get("X-Trace"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5","owned_by":"openai"},{"id":"claude-4","owned_by":"anthropic"}]}`))
	}))
	defer srv.Close()

	models, err := FetchModels(context.Background(), srv.Client(), srv.URL, "sk-abc", map[string]string{"X-Trace": "ok"})
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0].ID != "claude-4" || models[1].ID != "gpt-5" {
		t.Fatalf("unexpected models: %+v", models)
	}

	rec := WithBaseURL(&accounts.Record{UID: "u1", Realm: "zako"}, srv.URL)
	if got := BaseURLOf(rec, ""); got != srv.URL {
		t.Fatalf("BaseURLOf = %q, want %q", got, srv.URL)
	}
}
