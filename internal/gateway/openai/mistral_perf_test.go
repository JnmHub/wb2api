package openai

import (
	"bytes"
	"encoding/json"
	"fmt"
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

func TestMistralDeepSeekSkipsInlineReasoningWrapper(t *testing.T) {
	src := strings.NewReader("data: [DONE]\n\n")
	if got := deepSeekReasoningBody(&request{
		r:     httptest.NewRequest("POST", "/v1/chat/completions", nil),
		realm: realm.Mistral,
		model: "deepseek-v4-1-flash-1017",
	}, src); got != src {
		t.Fatal("mistral deepseek must not wrap with deepSeekReasoningStream")
	}
	if got := deepSeekReasoningBody(&request{
		r:     httptest.NewRequest("POST", "/v1/chat/completions", nil),
		realm: realm.Raccoon,
		model: "deepseek-v4-1-flash-1017",
	}, src); got == src {
		t.Fatal("raccoon deepseek must keep deepSeekReasoningStream wrapper")
	}
}

func TestMistralInlineStreamAndAggregateParity(t *testing.T) {
	const literalToolTag = `<tool_call>{"name":"demo","arguments":{}}</tool_call>`
	for _, tc := range []struct {
		name     string
		model    string
		thinking string
	}{
		{name: "deepseek_alias", model: "deepseek-v4.1-flash-1017", thinking: `[{"type":"text","text":"先"},{"type":"text","text":"思考"}]`},
		{name: "glm_typed_content", model: "zai-glm-5-3", thinking: `"先思考"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, stream := range []bool{true, false} {
				t.Run(fmt.Sprintf("stream_%t", stream), func(t *testing.T) {
					up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "text/event-stream")
						frames := []string{
							fmt.Sprintf(`{"id":"m1","object":"chat.completion.chunk","created":1795955984,"model":"deepseek-v4-1-flash-1017","choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":%s},{"type":"text","text":"第一段"}]},"finish_reason":null}],"p":"pad1"}`, tc.thinking),
							fmt.Sprintf(`{"id":"m1","object":"chat.completion.chunk","created":1795955984,"model":"deepseek-v4-1-flash-1017","choices":[{"index":0,"delta":{"content":%q},"finish_reason":null}],"p":"pad2"}`, literalToolTag),
							`{"id":"m1","object":"chat.completion.chunk","created":1795955984,"model":"deepseek-v4-1-flash-1017","choices":[{"index":0,"delta":{"content":"结束"},"finish_reason":"stop"}],"usage":{"prompt_tokens":17,"completion_tokens":26,"total_tokens":43},"p":"pad3"}`,
						}
						for _, f := range frames {
							_, _ = fmt.Fprintf(w, "data: %s\n\n", f)
							if fl, ok := w.(http.Flusher); ok {
								fl.Flush()
							}
						}
						_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
					}))
					defer up.Close()

					rec := mistral.AdoptKey(&accounts.Record{
						UID: "ms-perf-1", Realm: realm.Mistral, Enabled: true, Weight: 1,
					}, "mstrl_perf_test_key_123456", mistral.ScopeVibe, 300)
					dir := t.TempDir()
					st := settings.Open(dir)
					h := &Handler{
						Pool:             pool.New([]*accounts.Record{rec}),
						Settings:         st,
						Up:               upstream.NewManager(upstream.Timeouts{Dial: 2 * time.Second, TLS: 2 * time.Second, ResponseHeader: 5 * time.Second, Idle: 5 * time.Second}),
						UpstreamOverride: up.URL,
					}
					defer h.Up.CloseIdle()

					reqBody := fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":"hello"}]}`, tc.model, stream)
					req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("X-Realm", realm.Mistral)
					rw := httptest.NewRecorder()
					h.ServeHTTP(rw, req)
					if rw.Code != http.StatusOK {
						t.Fatalf("status=%d body=%s", rw.Code, rw.Body.String())
					}

					raw := rw.Body.Bytes()
					if stream {
						var content, reasoning strings.Builder
						var totalTokens int
						for _, line := range bytes.Split(raw, []byte("\n")) {
							data := sseData(line)
							if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
								continue
							}
							var obj map[string]any
							if err := json.Unmarshal(data, &obj); err != nil {
								t.Fatalf("invalid SSE JSON %q: %v", data, err)
							}
							if _, hasP := obj["p"]; hasP {
								t.Fatalf("padding field 'p' leaked to client: %s", data)
							}
							if obj["model"] != tc.model {
								t.Fatalf("model = %v, want %q", obj["model"], tc.model)
							}
							if u, ok := obj["usage"].(map[string]any); ok {
								if n, ok := u["total_tokens"].(float64); ok {
									totalTokens = int(n)
								}
							}
							if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
								ch, _ := choices[0].(map[string]any)
								d, _ := ch["delta"].(map[string]any)
								if s, ok := d["content"].(string); ok {
									content.WriteString(s)
								}
								if s, ok := d["reasoning_content"].(string); ok {
									reasoning.WriteString(s)
								}
							}
						}
						wantContent := "第一段" + literalToolTag + "结束"
						if content.String() != wantContent {
							t.Fatalf("stream content = %q, want %q", content.String(), wantContent)
						}
						if reasoning.String() != "先思考" {
							t.Fatalf("stream reasoning = %q, want 先思考", reasoning.String())
						}
						if totalTokens != 43 {
							t.Fatalf("stream total_tokens = %d, want 43", totalTokens)
						}
					} else {
						var obj map[string]any
						if err := json.Unmarshal(raw, &obj); err != nil {
							t.Fatalf("invalid JSON response: %v (%s)", err, raw)
						}
						choices, _ := obj["choices"].([]any)
						if len(choices) != 1 {
							t.Fatalf("expected 1 choice, got %v", obj)
						}
						msg, _ := choices[0].(map[string]any)["message"].(map[string]any)
						if msg["reasoning_content"] != "先思考" {
							t.Fatalf("aggregate reasoning = %v, want 先思考", msg["reasoning_content"])
						}
						gotContent, _ := msg["content"].(string)
						if !strings.Contains(gotContent, "第一段") || !strings.Contains(gotContent, "结束") {
							t.Fatalf("aggregate content missing segments: %q", gotContent)
						}
					}
				})
			}
		})
	}
}

func TestMistralOutboundCacheReusesSameScopeAndIsolatesScopeSwitch(t *testing.T) {
	payload := jsonx.NewObj()
	payload.Set("model", "deepseek-v4.1-flash-1017")
	msg := jsonx.NewObj()
	msg.Set("role", "user")
	msg.Set("content", "hello")
	msg.Set("startsNewUserRequest", true) // stripped by whitelist
	payload.Set("messages", []any{msg})
	payload.Set("stream", true)

	recVibe1 := mistral.AdoptKey(&accounts.Record{UID: "ms-v1", Realm: realm.Mistral, Enabled: true},
		"mstrl_vibe_key_one_12345", mistral.ScopeVibe, 300)
	recVibe2 := mistral.AdoptKey(&accounts.Record{UID: "ms-v2", Realm: realm.Mistral, Enabled: true},
		"mstrl_vibe_key_two_12345", mistral.ScopeVibe, 300)
	recStudio := mistral.AdoptKey(&accounts.Record{UID: "ms-s1", Realm: realm.Mistral, Enabled: true},
		"mstrl_studio_key_one_123", mistral.ScopeStudio, 30)

	h := &Handler{Settings: settings.Open(t.TempDir())}
	q := &request{
		realm:      realm.Mistral,
		model:      "deepseek-v4.1-flash-1017",
		payload:    payload,
		sessionKey: "sess-abc",
		turnID:     "turn-123",
	}

	out1 := h.buildOutbound(q, recVibe1, "")
	if out1.err != nil {
		t.Fatal(out1.err)
	}
	out2 := h.buildOutbound(q, recVibe2, "")
	if out2.err != nil {
		t.Fatal(out2.err)
	}
	if len(out1.body) == 0 || &out1.body[0] != &out2.body[0] {
		t.Fatal("expected second vibe key attempt to reuse cached outbound body slice")
	}
	if !bytes.Contains(out1.body, []byte(`"metadata"`)) {
		t.Fatalf("vibe body missing metadata: %s", out1.body)
	}
	if bytes.Contains(out1.body, []byte(`startsNewUserRequest`)) {
		t.Fatalf("private field survived sanitization: %s", out1.body)
	}

	outStudio := h.buildOutbound(q, recStudio, "")
	if outStudio.err != nil {
		t.Fatal(outStudio.err)
	}
	if bytes.Contains(outStudio.body, []byte(`"metadata"`)) {
		t.Fatalf("studio body must not inherit cached vibe metadata: %s", outStudio.body)
	}
}

func BenchmarkMistralRewriteFramePaddingOnly(b *testing.B) {
	line := []byte(livePaddingFrame)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		out := mistralRewriteFrame(line)
		if len(out) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkMistralRewriteFrameTypedArray(b *testing.B) {
	line := []byte(liveTypedFrame)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		out := mistralRewriteFrame(line)
		if len(out) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkMistralChunkInlinePipe(b *testing.B) {
	data := sseData([]byte(livePaddingFrame))
	pinned := json.RawMessage(`"mistral-small-latest"`)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, isErr := upstreamSSEError(data); isErr {
			b.Fatal("unexpected error")
		}
		c, ok := parseChunk(data)
		if !ok {
			b.Fatal("parse failed")
		}
		c.normalizeMistral()
		c.top["model"] = pinned
		if !c.clean() {
			b.Fatal("dropped")
		}
		out, err := c.encodeTracked()
		if err != nil || len(out) == 0 {
			b.Fatal(err)
		}
	}
}

func BenchmarkMistralRecordAllowsModel(b *testing.B) {
	rec := mistral.AdoptKey(&accounts.Record{UID: "ms-b1", Realm: realm.Mistral, Enabled: true},
		"mstrl_bench_key_12345678", mistral.ScopeVibe, 300)
	rec = mistral.WithModels(rec, []string{
		"mistral-large-4", "deepseek-v4-1-flash-1017", "zai-glm-5-3", "mistral-small-latest",
		"devstral-latest", "codestral-latest", "magistral-medium-latest", "custom-discovered-model",
	}, time.Now())

	b.Run("PresetHit", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if !mistral.RecordAllowsModel(rec, "deepseek-v4.1-flash-1017") {
				b.Fatal("expected true")
			}
		}
	})
	b.Run("OldAllowsModelWithModelsDiscovered", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if !mistral.AllowsModel(mistral.ModelsDiscovered(rec), "deepseek-v4.1-flash-1017") {
				b.Fatal("expected true")
			}
		}
	})
}

var _ = io.Discard
