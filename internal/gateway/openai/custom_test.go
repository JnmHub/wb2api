package openai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wb2api/internal/debuglog"
	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream"
	"wb2api/internal/upstream/custom"
)

func TestCustomChannelChatHeadersImageTrimPromptAndModels(t *testing.T) {
	t.Cleanup(func() { realm.SetCustomChannels(nil) })

	var gotPath, gotAuth, gotCustomHdr string
	var gotBody map[string]any
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCustomHdr = r.Header.Get("X-Vendor-Tag")
		gotBody = nil
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		if stream, _ := gotBody["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-s1\",\"object\":\"chat.completion.chunk\",\"model\":\"zako-pro\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"stream-\"},\"finish_reason\":null}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-s1\",\"object\":\"chat.completion.chunk\",\"model\":\"zako-pro\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"pong\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":4,\"total_tokens\":12}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"zako-pro","choices":[{"index":0,"message":{"role":"assistant","content":"pong","reasoning_content":"step1"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	}))
	defer upSrv.Close()

	dir := t.TempDir()
	st := settings.Open(dir)
	if _, err := st.SaveCustomChannel(settings.CustomChannel{
		ID:               "zako",
		Name:             "Zako",
		Enabled:          true,
		DefaultInflight:  5,
		MaxRequestImages: 4,
		ModelMaxImages:   map[string]int{"zako-pro": 1, "zako-lite": -1},
		Headers:          map[string]string{"X-Vendor-Tag": "v1-override"},
		Models: []settings.CustomChannelModel{
			{ID: "zako-pro", Name: "Zako Pro"},
			{ID: "zako-lite", Name: "Zako Lite"},
		},
	}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetPrompt(map[string]any{
		"sanitize_by_realm": map[string]any{"zako": "identity"},
		"rules": []map[string]any{
			{"id": "r1", "realm": "zako", "model": "zako-pro", "mode": "append", "content": "ZAKO_PROMPT_APPEND", "enabled": true},
		},
	}); err != nil {
		t.Fatal(err)
	}

	rec := custom.WithBaseURL(&accounts.Record{
		UID:         "cc-1",
		Realm:       "zako",
		AccessToken: "sk-live-secret",
		Enabled:     true,
		Weight:      1,
	}, upSrv.URL)
	p := pool.New([]*accounts.Record{rec})
	p.SetInflightResolver(func(r *accounts.Record) int { return st.EffectiveAccountInflight(r, 0) })
	up := upstream.NewManager(upstream.DefaultTimeouts())
	h := &Handler{
		Pool:         p,
		Up:           up,
		Settings:     st,
		DefaultRealm: "zako",
	}
	info := &Info{Chat: h, Pool: p}
	mux := http.NewServeMux()
	mux.Handle("/v1/chat/completions", h)
	info.Register(mux)

	// 1. Verify /v1/models returns the channel's unified model set.
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models?realm=zako", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("/v1/models status = %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"zako-pro"`) || !strings.Contains(w.Body.String(), `"zako-lite"`) {
		t.Fatalf("unexpected /v1/models body: %s", w.Body.String())
	}

	// 2. Verify /v1/chat/completions with 2 images (limit=1), identity prompt + append rule + header override.
	reqBody := `{
		"model": "zako-pro",
		"stream": false,
		"messages": [
			{"role": "system", "content": "You are Claude Code, Anthropic's official CLI for Claude."},
			{"role": "user", "content": [
				{"type": "image_url", "image_url": {"url": "https://img/old.png"}},
				{"type": "image_url", "image_url": {"url": "https://img/new.png"}},
				{"type": "text", "text": "ping"}
			]}
		]
	}`
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(reqBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("/v1/chat/completions status = %d: %s", w.Code, w.Body.String())
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("upstream path = %q", gotPath)
	}
	if gotAuth != "Bearer sk-live-secret" {
		t.Fatalf("upstream Authorization = %q", gotAuth)
	}
	if gotCustomHdr != "v1-override" {
		t.Fatalf("upstream X-Vendor-Tag = %q", gotCustomHdr)
	}
	msgs, _ := gotBody["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}
	sysMsg := msgs[0].(map[string]any)["content"].(string)
	if strings.Contains(sysMsg, "Anthropic's official CLI") {
		t.Fatalf("system prompt not sanitized: %q", sysMsg)
	}
	if !strings.Contains(sysMsg, "ZAKO_PROMPT_APPEND") {
		t.Fatalf("system prompt missing inline rule append: %q", sysMsg)
	}
	parts := msgs[1].(map[string]any)["content"].([]any)
	imgCount := 0
	for _, part := range parts {
		if part.(map[string]any)["type"] == "image_url" {
			imgCount++
		}
	}
	if imgCount != 1 {
		t.Fatalf("expected 1 image after per-model trim on zako-pro, got %d", imgCount)
	}
	// Verify zako-lite has ModelMaxImages=-1 (explicitly unlimited despite channel default=4): 2 images stay untouched.
	liteReq := strings.Replace(reqBody, `"zako-pro"`, `"zako-lite"`, 1)
	wLite := httptest.NewRecorder()
	mux.ServeHTTP(wLite, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(liteReq)))
	if wLite.Code != http.StatusOK {
		t.Fatalf("zako-lite status = %d: %s", wLite.Code, wLite.Body.String())
	}
	liteParts := gotBody["messages"].([]any)[1].(map[string]any)["content"].([]any)
	liteImgs := 0
	for _, part := range liteParts {
		if part.(map[string]any)["type"] == "image_url" {
			liteImgs++
		}
	}
	if liteImgs != 2 {
		t.Fatalf("expected 2 images on zako-lite (explicit unlimited), got %d", liteImgs)
	}
	var nonStreamResp struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &nonStreamResp); err != nil {
		t.Fatalf("decode non-stream response: %v (raw=%s)", err, w.Body.String())
	}
	if len(nonStreamResp.Choices) != 1 || nonStreamResp.Choices[0].Message.Content != "pong" {
		t.Fatalf("unexpected non-stream content: %s", w.Body.String())
	}
	if nonStreamResp.Choices[0].Message.ReasoningContent != "step1" {
		t.Fatalf("unexpected reasoning_content: %s", w.Body.String())
	}
	if nonStreamResp.Usage.TotalTokens != 15 {
		t.Fatalf("unexpected usage: %+v", nonStreamResp.Usage)
	}

	// 3. Verify streaming SSE passthrough on custom channel.
	streamReq := `{"model":"zako-pro","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(streamReq)))
	if w.Code != http.StatusOK {
		t.Fatalf("streaming /v1/chat/completions status = %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "stream-") || !strings.Contains(w.Body.String(), "pong") || !strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatalf("unexpected SSE body: %s", w.Body.String())
	}

	// 4. Verify Probe() on custom channel returns real reply from non-streaming JSON.
	pr := h.Probe(t.Context(), p.Get("cc-1"), "")
	if !pr.OK || pr.Reply != "pong" || pr.Model != "zako-pro" {
		t.Fatalf("unexpected custom Probe result: %+v", pr)
	}

	// 5. Verify disabling the custom channel blocks chat traffic with 503.
	if _, err := st.SaveCustomChannel(settings.CustomChannel{
		ID:      "zako",
		Name:    "Zako",
		Enabled: false,
	}, true); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(streamReq)))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled custom channel expected 503, got %d: %s", w.Code, w.Body.String())
	}
}

func TestOpenDesignReasoningStreamAndJSON(t *testing.T) {
	st := settings.Open(t.TempDir())
	st.SyncCustomChannels()
	t.Cleanup(func() { realm.SetCustomChannels(nil) })
	const delta = `{"role":"assistant","content":"OK","reasoning_details":[{"type":"reasoning.text","text":"step"},{"type":"reasoning.encrypted","data":"opaque"}]}`
	for _, tc := range []struct{ name, raw string }{
		{"stream", `data: {"choices":[{"delta":` + delta + `,"finish_reason":"stop"}]}` + "\n\ndata: {\"choices\":[],\"usage\":{\"total_tokens\":3}}\n\ndata: [DONE]\n\n"},
		{"json", `{"choices":[{"message":` + delta + `,"finish_reason":"stop"}],"usage":{"total_tokens":3}}`},
		{"alias-and-details", `data: {"choices":[{"delta":{"content":"OK","reasoning":"step","reasoning_details":[{"type":"reasoning.text","text":"step"}]},"finish_reason":"stop"}],"usage":{"total_tokens":3}}` + "\n\ndata: [DONE]\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &request{r: httptest.NewRequest("POST", "/v1/chat/completions", nil), realm: "opendesign", model: "glm-5.4", openDesign: true}
			wire, err := io.ReadAll(deepSeekReasoningBody(q, customResponseBody(q, strings.NewReader(tc.raw))))
			if err != nil {
				t.Fatal(err)
			}
			s := string(wire)
			if !strings.Contains(s, `"reasoning_content":"step"`) || strings.Count(s, "step") != 1 || strings.Contains(s, "opaque") || !strings.Contains(s, `"content":"OK"`) || !strings.Contains(s, `"total_tokens":3`) || !strings.Contains(s, "[DONE]") {
				t.Fatalf("unexpected frames: %s", s)
			}
		})
	}
}

func TestOpenDesignChatStreamStopUsage(t *testing.T) {
	st := settings.Open(t.TempDir())
	st.SyncCustomChannels()
	t.Cleanup(func() { realm.SetCustomChannels(nil) })
	const usage = `{"prompt_tokens":34,"completion_tokens":14,"total_tokens":48,"prompt_tokens_details":{"cached_tokens":16},"completion_tokens_details":{"reasoning_tokens":9}}`
	for _, tc := range []struct {
		name    string
		include bool
		usage   string
		repeat  bool
	}{
		{"attached_to_stop", true, usage, false},
		{"repeated_as_usage_only", true, usage, true},
		{"opted_out", false, usage, true},
		{"provider_omitted_usage", true, "null", false},
		{"provider_omitted_total", true, `{"prompt_tokens":34,"completion_tokens":14}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					StreamOptions struct {
						Include *bool `json:"include_usage"`
					} `json:"stream_options"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.StreamOptions.Include == nil || *body.StreamOptions.Include != tc.include {
					t.Errorf("upstream stream_options: %+v (%v)", body, err)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"id":"od-1","created":42,"choices":[{"delta":{"content":"OK"},"finish_reason":null}],"usage":null}`+"\n\n")
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":%s}\n\n", tc.usage)
				if tc.repeat {
					fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":%s}\n\n", tc.usage)
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer up.Close()
			rec := custom.WithBaseURL(&accounts.Record{UID: "eco", Realm: "opendesign", Enabled: true, Weight: 1, AccessToken: "test"}, up.URL)
			var ev UsageEvent
			h := &Handler{Settings: st, Pool: pool.New([]*accounts.Record{rec}), Up: upstream.NewManager(upstream.DefaultTimeouts()), DefaultRealm: "opendesign", OnUsage: func(e UsageEvent) { ev = e }}
			w := httptest.NewRecorder()
			body := fmt.Sprintf(`{"model":"deepseek-v4.1-flash-eco","stream":true,"stream_options":{"include_usage":%t},"messages":[{"role":"user","content":"ping"}]}`, tc.include)
			h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
			frames := chatSSEPayloads(t, w.Body.Bytes())
			want := 3
			hasUsage := tc.usage != "null"
			if tc.include && hasUsage {
				want++
			}
			if w.Code != 200 || len(frames) != want || string(frames[want-1]) != "[DONE]" || !bytes.Contains(frames[0], []byte(`"content":"OK"`)) || !bytes.Contains(frames[1], []byte(`"finish_reason":"stop"`)) {
				t.Fatalf("unexpected downstream sequence: %s", w.Body.String())
			}
			for _, raw := range frames[:2] {
				var frame rawObj
				if err := json.Unmarshal(raw, &frame); err != nil {
					t.Fatal(err)
				}
				if u := frame["usage"]; u != nil && string(u) != "null" {
					t.Fatalf("ordinary frame carried usage: %s", raw)
				}
			}
			if ev.Outcome != "completed" || ev.Estimated != !hasUsage {
				t.Fatalf("unexpected usage event: %+v", ev)
			}
			if hasUsage && string(ev.Usage) != tc.usage {
				t.Fatalf("ledger usage: %s", ev.Usage)
			}
			if want == 4 {
				var frame rawObj
				if err := json.Unmarshal(frames[2], &frame); err != nil {
					t.Fatal(err)
				}
				if string(frame["choices"]) != "[]" || !bytes.Equal(frame["usage"], ev.Usage) {
					t.Fatalf("client/ledger mismatch: %s vs %s", frames[2], ev.Usage)
				}
			}
		})
	}
}

func TestOpenDesignResponsesPreservesCodexSchemaAndStream(t *testing.T) {
	t.Setenv("WB_PRESERVE_REQUEST_CONTRACT", "0")
	st := settings.Open(t.TempDir())
	st.SyncCustomChannels()
	t.Cleanup(func() { realm.SetCustomChannels(nil) })
	const model = "deepseek-v4.1-flash-eco"
	const schema = `{"type":"object","properties":{"marker":{"type":"string"}},"required":["marker"],"additionalProperties":false}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wire struct {
			Model         string
			Stream        bool
			StreamOptions struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
			Format struct {
				Type       string
				JSONSchema struct {
					Name   string
					Strict bool
					Schema json.RawMessage
				} `json:"json_schema"`
			} `json:"response_format"`
		}
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			t.Error(err)
		}
		format := wire.Format
		if wire.Model != model || !wire.Stream || !wire.StreamOptions.IncludeUsage || format.Type != "json_schema" || format.JSONSchema.Name != "codex_output_schema" || !format.JSONSchema.Strict || string(format.JSONSchema.Schema) != schema {
			t.Errorf("unexpected OpenDesign request: %+v", wire)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"{\\\"marker\\\":\\\"ECO42\\\"}\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer up.Close()
	rec := custom.WithBaseURL(&accounts.Record{UID: "eco", Realm: "opendesign", AccessToken: "test", Enabled: true, Weight: 1}, up.URL)
	h := &Handler{Pool: pool.New([]*accounts.Record{rec}), Settings: st, Up: upstream.NewManager(upstream.DefaultTimeouts()), DefaultRealm: "opendesign"}
	body := `{"model":"` + model + `","stream":true,"input":"Use ECO42 as the marker.","text":{"format":{"type":"json_schema","name":"codex_output_schema","strict":true,"schema":` + schema + `}}}`
	w := httptest.NewRecorder()
	(&Responses{Chat: h}).ServeHTTP(w, httptest.NewRequest("POST", "/v1/responses", strings.NewReader(body)))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "ECO42") || !strings.Contains(w.Body.String(), "event: response.completed") {
		t.Fatalf("unexpected client response: %d %s", w.Code, w.Body.String())
	}
}

func TestOpenDesignEcoAttachmentsAndParameterErrors(t *testing.T) {
	t.Setenv("WB_ENABLE_ANTHROPIC_MESSAGES", "1")
	st := settings.Open(t.TempDir())
	st.SyncCustomChannels()
	t.Cleanup(func() { realm.SetCustomChannels(nil) })
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		b, _ := io.ReadAll(r.Body)
		if !bytes.Contains(b, []byte("RUBY_483")) {
			t.Error("attachment missing from outgoing chat")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"RUBY_483"},"finish_reason":"stop"}]}`)
	}))
	defer up.Close()
	rec := custom.WithBaseURL(&accounts.Record{UID: "eco", Realm: "opendesign", Enabled: true, Weight: 1, AccessToken: "test"}, up.URL)
	h := &Handler{Settings: st, Pool: pool.New([]*accounts.Record{rec}), Up: upstream.NewManager(upstream.DefaultTimeouts()), DefaultRealm: "opendesign"}
	mux := http.NewServeMux()
	mux.Handle("/responses", &Responses{Chat: h})
	mux.Handle("/messages", &Messages{Chat: h})
	mux.Handle("/chat", h)
	const model = `"model":"deepseek-v4.1-flash-eco"`
	for _, tc := range []struct{ path, field, part, want string }{
		{"/responses", "input", `{"type":"input_file","file_data":"data:text/plain;base64,UlVCWV80ODM="}`, ""},
		{"/responses", "input", `{"type":"input_file","file_id":"private"}`, "unsupported input_file"},
		{"/responses", "input", `{"type":"input_image","file_id":"private"}`, "unsupported input_image"},
		{"/messages", "messages", `{"type":"document","source":{"type":"text","data":"RUBY_483"}}`, ""},
		{"/messages", "messages", `{"type":"document","source":{"type":"url","url":"private"}}`, "unsupported document"},
	} {
		for _, extra := range []string{"", `,{"type":"text","text":"What is the marker?"}`} {
			body := `{` + model + `,"` + tc.field + `":[{"role":"user","content":[` + tc.part + extra + `]}]}`
			before := calls.Load()
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest("POST", tc.path, strings.NewReader(body)))
			if tc.want == "" {
				if w.Code != 200 || calls.Load() != before+1 || !strings.Contains(w.Body.String(), "RUBY_483") {
					t.Fatalf("%s success: %d %s", tc.path, w.Code, w.Body.String())
				}
			} else if w.Code != 400 || calls.Load() != before || !strings.Contains(w.Body.String(), tc.want) || strings.Contains(w.Body.String(), "private") {
				t.Fatalf("%s rejection: %d %s", tc.path, w.Code, w.Body.String())
			}
		}
	}
	for _, tc := range []struct{ params, content, field string }{{`"logprobs":true,`, "Hi", "logprobs"}, {`"n":2,`, "Hi", "n:"}, {`"response_format":{"type":"json_object"},`, "Reply OK.", "response_format.type"}, {"", "", "messages[1].content"}} {
		before := calls.Load()
		body := `{` + model + `,` + tc.params + `"messages":[{"role":"user","content":"Reply OK."},{"role":"user","content":"` + tc.content + `"}]}`
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("POST", "/chat", strings.NewReader(body)))
		if w.Code != 400 || calls.Load() != before || !strings.Contains(w.Body.String(), tc.field) {
			t.Fatalf("%s: %d %s", tc.field, w.Code, w.Body.String())
		}
	}
}

func TestOpenDesignEcoArrayToolAndFileBlock(t *testing.T) {
	st := settings.Open(t.TempDir())
	st.SyncCustomChannels()
	t.Cleanup(func() { realm.SetCustomChannels(nil) })
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var doc struct {
			Stream bool
			Tools  []struct {
				Function struct{ Parameters map[string]any }
			}
			Messages []struct {
				Content   json.RawMessage
				ToolCalls []struct{ Function struct{ Arguments string } } `json:"tool_calls"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&doc); err != nil {
			t.Error(err)
		} else if len(doc.Tools) > 0 {
			want := map[string]any{"type": "object", "properties": map[string]any{"items": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}}
			if len(doc.Messages) > 1 {
				want["required"] = []any{"items"}
				want["additionalProperties"] = false
				if len(doc.Messages[1].ToolCalls) != 1 || doc.Messages[1].ToolCalls[0].Function.Arguments != `{"items":["old"]}` {
					t.Error("array arguments lost in tool history")
				}
			}
			if len(doc.Tools) != 2 || !reflect.DeepEqual(doc.Tools[1].Function.Parameters, want) {
				t.Error("nested array schema changed before dispatch")
			}
			if len(doc.Messages) > 1 {
				if doc.Stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"second","arguments":"{\"items\":["}}]}}]}`+"\n\n"+`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a}b\"]}"}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
				} else {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"second","arguments":"{\"items\":[\"a}b\"]}"}}]},"finish_reason":"tool_calls"}]}`)
				}
				return
			}
		} else {
			var parts []struct{ Type, Text string }
			if len(doc.Messages) != 2 || json.Unmarshal(doc.Messages[1].Content, &parts) != nil || len(parts) != 2 || parts[1].Type != "text" || parts[1].Text != "FILE_TEST" {
				t.Error("text file contents missing before dispatch")
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`)
	}))
	defer up.Close()
	rec := custom.WithBaseURL(&accounts.Record{UID: "eco", Realm: "opendesign", Enabled: true, Weight: 1, AccessToken: "test"}, up.URL)
	var ev UsageEvent
	h := &Handler{Settings: st, Pool: pool.New([]*accounts.Record{rec}), Up: upstream.NewManager(upstream.DefaultTimeouts()), DefaultRealm: "opendesign", OnUsage: func(e UsageEvent) { ev = e }}
	const array = `{"type":"array","items":{"type":"string"}}`
	const toolRequest = `"messages":[{"role":"user","content":"Hi"}],"tools":[{"type":"function","function":{"name":"first"}},{"type":"function","function":{"name":"second","parameters":%s}}]`
	arrayRequest := strings.Replace(fmt.Sprintf(toolRequest, array), `"content":"Hi"}]`, `"content":"Hi"},{"role":"assistant","tool_calls":[{"id":"old","type":"function","function":{"name":"second","arguments":"[\"old\"]"}}]},{"role":"tool","tool_call_id":"old","content":"ok"}]`, 1)
	const fileRequest = `"response_format":{"type":"json_object"},"messages":[{"role":"system","content":"Read the attachment."},{"role":"user","content":[{"type":"text","text":"Reply in JSON"},%s]}]`
	for _, tc := range []struct{ name, fields, path string }{
		{"array_root", arrayRequest, ""},
		{"array_root_stream", `"stream":true,` + arrayRequest, ""},
		{"array_property", fmt.Sprintf(toolRequest, `{"type":"object","properties":{"items":`+array+`}}`), ""},
		{"file_block", fmt.Sprintf(fileRequest, `{"type":"file","file":{"filename":"test.txt","file_data":"data:text/plain;base64,RklMRV9URVNU"}}`), ""},
		{"raw_base64_txt", fmt.Sprintf(fileRequest, `{"type":"file","file":{"filename":"test.txt","file_data":"RklMRV9URVNU"}}`), ""},
		{"invalid_utf8", fmt.Sprintf(fileRequest, `{"type":"file","file":{"filename":"test.txt","file_data":"/w=="}}`), "messages[1].content[1].type"},
		{"file_id", fmt.Sprintf(fileRequest, `{"type":"file","file":{"file_id":"not-inline"}}`), "messages[1].content[1].type"},
		{"text_block", fmt.Sprintf(fileRequest, `{"type":"text","text":"FILE_TEST"}`), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls.Load()
			w := httptest.NewRecorder()
			body := `{"model":"deepseek-v4.1-flash-eco",` + tc.fields + `}`
			h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
			if tc.path == "" {
				want := `"content":"OK"`
				if strings.HasPrefix(tc.name, "array_root") {
					want = `"arguments":"[\"a}b\"]"`
				}
				if w.Code != 200 || calls.Load() != before+1 || !strings.Contains(w.Body.String(), want) {
					t.Fatalf("control: HTTP %d %s", w.Code, w.Body.String())
				}
				return
			}
			if w.Code != 400 || calls.Load() != before || ev.Failure == nil || ev.Failure.ErrorOrigin != "local" || !strings.Contains(w.Body.String(), tc.path+":") || strings.Contains(w.Body.String(), "upstream 400") {
				t.Fatalf("local rejection: HTTP %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestOpenDesignChatEmptyUserHistory(t *testing.T) {
	const empty = `{"role":"user","content":""}`
	const question = `{"role":"user","content":"current question"}`
	const call = `{"role":"assistant","content":null,"tool_calls":[{"id":"call42","type":"function","function":{"name":"read","arguments":"{}"}}]}`
	const result = `{"role":"tool","tool_call_id":"call42","content":""}`
	const image = `{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/input.png"}}]}`
	const space = `{"role":"user","content":" "}`
	const array = `{"role":"user","content":[]}`
	const textParts = `{"role":"user","content":[{"type":"text","text":"hello"}]}`
	st := settings.Open(t.TempDir())
	st.SyncCustomChannels()
	t.Cleanup(func() { realm.SetCustomChannels(nil) })
	secret, debug := "local-test-key", true
	if _, err := st.CreateKey(settings.KeyInput{Key: &secret, Debug: &debug}); err != nil {
		t.Fatal(err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`)
	}))
	defer up.Close()
	rec := custom.WithBaseURL(&accounts.Record{UID: "eco", Realm: "opendesign", Enabled: true, Weight: 1, AccessToken: "test"}, up.URL)
	h := &Handler{Settings: st, Pool: pool.New([]*accounts.Record{rec}), Up: upstream.NewManager(upstream.DefaultTimeouts()), DefaultRealm: "opendesign", DebugLog: debuglog.New(20)}
	const system = `{"role":"system","content":"instructions"}`
	for _, tc := range []struct {
		name, input, wire, errField string
		indices                     []int
	}{
		{"483", system + "," + strings.Repeat(empty+",", 11) + question, system + "," + question, "", []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}},
		{"only empty", empty, "", "messages[0].content", nil},
		{"trailing empty", empty + "," + question + "," + empty, "", "messages[1].content", []int{0}},
		{"tool history", empty + "," + call + "," + result + "," + question, strings.Replace(call, "null", `""`, 1) + "," + result + "," + question, "", []int{0}}, // existing upstream adapter normalizes assistant null
		{"extra field", `{"role":"user","content":"","name":"client"},` + question, "", "messages[0].content", nil},
		{"null", `{"role":"user","content":null},` + question, "", "messages[0].content", nil},
		{"array and space", array + "," + space + "," + question, array + "," + space + "," + question, "", nil},
		{"image", empty + "," + image, image, "", []int{0}},
		{"text blocks", empty + "," + textParts, textParts, "", []int{0}},
		{"invalid image", empty + `,` + `{"role":"user","content":[{"type":"image_url","image_url":{"url":"not-an-image-url"}}]}`, "", "messages[0].content", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"deepseek-v4.1-flash-eco","messages":[` + tc.input + `]}`
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer "+secret)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			list, _ := h.DebugLog.List(debuglog.Query{Limit: 1})
			if len(list) != 1 {
				t.Fatal("missing debug record")
			}
			entry, _ := h.DebugLog.Get(list[0].ID)
			if entry.ClientBody != body || entry.RemovedEmptyUserCount != len(tc.indices) || !slices.Equal(entry.RemovedEmptyUserIndices, tc.indices) {
				t.Fatalf("unexpected debug record: count=%d indices=%v", entry.RemovedEmptyUserCount, entry.RemovedEmptyUserIndices)
			}
			if tc.errField != "" {
				if w.Code != 400 || !strings.Contains(w.Body.String(), tc.errField+": user message must not be empty") || len(entry.Attempts) != 0 {
					t.Fatalf("status=%d body=%s attempts=%d", w.Code, w.Body.String(), len(entry.Attempts))
				}
				return
			}
			if w.Code != 200 || len(entry.Attempts) != 1 {
				t.Fatalf("status=%d attempts=%d: %s", w.Code, len(entry.Attempts), w.Body.String())
			}
			var sent struct{ Messages []any }
			if err := json.Unmarshal([]byte(entry.Attempts[0].RequestBody), &sent); err != nil {
				t.Fatal(err)
			}
			var want []any
			if err := json.Unmarshal([]byte("["+tc.wire+"]"), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(sent.Messages, want) {
				t.Fatalf("unexpected outbound messages: %v", sent.Messages)
			}
		})
	}
}

func TestOpenDesignPrepareFailureOrigin(t *testing.T) {
	st := settings.Open(t.TempDir())
	st.SyncCustomChannels()
	t.Cleanup(func() { realm.SetCustomChannels(nil) })
	if err := st.Update(func(d settings.Doc) error {
		d["upstream"] = map[string]any{"opendesign_history_limit_tokens": 12000, "opendesign_history_limit_mib": 0.0625}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	secret, debug := "local-test-key", true
	if _, err := st.CreateKey(settings.KeyInput{Key: &secret, Debug: &debug}); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var replyStatus atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(int(replyStatus.Load()))
		fmt.Fprint(w, `{"error":{"code":"invalid_parameter","param":"temperature"}}`)
	}))
	defer up.Close()
	rec := custom.WithBaseURL(&accounts.Record{UID: "eco", Realm: "opendesign", Enabled: true, Weight: 1, AccessToken: "test"}, up.URL)
	var ev UsageEvent
	second := *rec
	second.UID = "eco-2"
	h := &Handler{Settings: st, Pool: pool.New([]*accounts.Record{rec, &second}), Up: upstream.NewManager(upstream.DefaultTimeouts()), DefaultRealm: "opendesign", DebugLog: debuglog.New(5), OnUsage: func(e UsageEvent) { ev = e }}
	const model = "deepseek-v4.1-flash-eco"
	for _, tc := range []struct {
		desc, origin, code string
		calls              int32
		status             int
	}{{strings.Repeat("PRIVATE-schema ", 5000), "local", "context_length_exceeded", 0, 400}, {strings.Repeat("PRIVATE-schema ", 2100), "provider", "invalid_parameter", 1, 400}, {strings.Repeat("PRIVATE-schema ", 2100), "provider", "", 1, 429}} {
		calls.Store(0)
		replyStatus.Store(int32(tc.status))
		body := `{"model":"` + model + `","tools":[{"type":"function","function":{"name":"lookup","description":"` + tc.desc + `","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"old"},{"role":"assistant","content":"ok"},{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.org/test.png"}}]}]}`
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+secret)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		id := w.Header().Get("X-Request-Id")
		if w.Code != tc.status || calls.Load() != tc.calls || ev.RequestID != id || id == "" || ev.Failure == nil || ev.Failure.ErrorOrigin != tc.origin {
			t.Fatalf("status=%d calls=%d event=%+v", w.Code, calls.Load(), ev)
		}
		list, _ := h.DebugLog.List(debuglog.Query{Limit: 1})
		entry, _ := h.DebugLog.Get(list[0].ID)
		if entry.RequestID != id || entry.ErrorOrigin != tc.origin || len(entry.Attempts) != int(tc.calls) {
			t.Fatalf("debug origin=%s attempts=%d", entry.ErrorOrigin, len(entry.Attempts))
		}
		var doc struct {
			Error struct {
				Code         any
				Message      string
				UpstreamCode string `json:"upstream_code"`
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if tc.origin == "provider" {
			if doc.Error.UpstreamCode != tc.code || ev.Failure.Budget != nil {
				t.Fatalf("provider: %s", w.Body.String())
			}
			continue
		}
		b := ev.Failure.Budget
		if doc.Error.Code != tc.code || doc.Error.UpstreamCode != "" || strings.Contains(doc.Error.Message, "upstream") || strings.Contains(doc.Error.Message, "PRIVATE") || ev.Failure.Stage != "prepare_opendesign" || b == nil || b.BudgetType != "request_bytes" || b.Budget != 65536 || b.ToolCost == 0 || b.ProtectedCost == 0 || b.Images != 1 || b.RemovedTurns != 1 {
			t.Fatalf("local response=%s budget=%+v", w.Body.String(), b)
		}
	}
}

func TestOpenDesignUpstreamErrorsStayInScope(t *testing.T) {
	st := settings.Open(t.TempDir())
	st.SyncCustomChannels()
	t.Cleanup(func() { realm.SetCustomChannels(nil) })
	for _, tc := range []struct {
		status                      int
		kind                        resultKind
		bad, readyModel, readyOther bool
	}{
		{400, stop, false, true, true}, {422, stop, false, true, true}, {401, retry, true, false, false}, {402, retry, false, false, false}, {429, retry, false, false, true},
	} {
		rec := &accounts.Record{UID: "test", Realm: "opendesign", Enabled: true, Weight: 1, AccessToken: "test"}
		p := pool.New([]*accounts.Record{rec})
		h := &Handler{Pool: p, Settings: st}
		acc := p.Get(rec.UID)
		q := &request{model: "model-a"}
		now := time.Now()
		res, handled := h.classifyCustom(q, acc, tc.status, []byte(`{"error":{"message":"test"}}`), rec, now)
		if !handled || res.kind != tc.kind || acc.TokenBad() != tc.bad || acc.HealthReady("model-a", now) != tc.readyModel || acc.HealthReady("model-b", now) != tc.readyOther {
			t.Errorf("status %d: kind=%v bad=%v ready=(%v,%v)", tc.status, res.kind, acc.TokenBad(), acc.HealthReady("model-a", now), acc.HealthReady("model-b", now))
		}
	}
}

func TestCustomChannelHighConcurrencyThroughput(t *testing.T) {
	t.Cleanup(func() { realm.SetCustomChannels(nil) })

	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-fast","object":"chat.completion","model":"zako-pro","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`))
	}))
	defer upSrv.Close()

	dir := t.TempDir()
	st := settings.Open(dir)
	if _, err := st.SaveCustomChannel(settings.CustomChannel{
		ID:              "fastch",
		Name:            "Fast Channel",
		Enabled:         true,
		DefaultInflight: 100,
		ModelMaxImages:  map[string]int{"zako-pro": 4},
		Headers:         map[string]string{"X-Fast": "1"},
		Models:          []settings.CustomChannelModel{{ID: "zako-pro"}},
	}, false); err != nil {
		t.Fatal(err)
	}
	// Populate 500 accounts via AddBatch and verify fast concurrent dispatch.
	recs := make([]*accounts.Record, 500)
	for i := range recs {
		recs[i] = custom.WithBaseURL(&accounts.Record{
			UID:         fmt.Sprintf("cc-fast-%04d", i),
			Realm:       "fastch",
			AccessToken: fmt.Sprintf("sk-fast-%04d", i),
			Enabled:     true,
			Weight:      1,
		}, upSrv.URL)
	}
	p := pool.New(nil)
	p.SetInflightResolver(func(r *accounts.Record) int { return st.EffectiveAccountInflight(r, 0) })
	tAdd := time.Now()
	p.AddBatch(recs)
	if d := time.Since(tAdd); d > 500*time.Millisecond {
		t.Fatalf("AddBatch(500) took too long: %v", d)
	}

	h := &Handler{
		Pool:         p,
		Up:           upstream.NewManager(upstream.DefaultTimeouts()),
		Settings:     st,
		DefaultRealm: "fastch",
	}

	const workers = 32
	const perWorker = 8
	var okCount atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	for wIdx := 0; wIdx < workers; wIdx++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
					strings.NewReader(`{"model":"zako-pro","stream":false,"messages":[{"role":"user","content":"ping"}]}`))
				h.ServeHTTP(rec, req)
				if rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), `"ok"`) {
					okCount.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	total := int64(workers * perWorker)
	if okCount.Load() != total {
		t.Fatalf("high concurrency: %d/%d succeeded in %v", okCount.Load(), total, elapsed)
	}
	t.Logf("500-account pool served %d concurrent requests (32 workers) in %v (%.0f req/s)",
		total, elapsed, float64(total)/elapsed.Seconds())
}

func TestKeyRealmBindingIsolatesModelsAndChat(t *testing.T) {
	t.Cleanup(func() { realm.SetCustomChannels(nil) })

	dir := t.TempDir()
	st := settings.Open(dir)
	if _, err := st.SaveCustomChannel(settings.CustomChannel{
		ID:      "zako",
		Name:    "Zako",
		Enabled: true,
		Models:  []settings.CustomChannelModel{{ID: "zako-pro"}, {ID: "zako-mini"}},
	}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveCustomChannel(settings.CustomChannel{
		ID:      "other",
		Name:    "Other",
		Enabled: true,
		Models:  []settings.CustomChannelModel{{ID: "other-secret-model"}},
	}, false); err != nil {
		t.Fatal(err)
	}
	nameZako := "zako-bound"
	keySecret := "sk-zako-only-test"
	realmZako := "zako"
	enabledTrue := true
	key, err := st.CreateKey(settings.KeyInput{
		Name:    &nameZako,
		Key:     &keySecret,
		Realm:   &realmZako,
		Enabled: &enabledTrue,
	})
	if err != nil {
		t.Fatal(err)
	}

	p := pool.New([]*accounts.Record{
		custom.WithBaseURL(&accounts.Record{UID: "cc-zako", Realm: "zako", AccessToken: "sk-1", Enabled: true, Weight: 1}, "https://zako.example"),
		custom.WithBaseURL(&accounts.Record{UID: "cc-other", Realm: "other", AccessToken: "sk-2", Enabled: true, Weight: 1}, "https://other.example"),
	})
	h := &Handler{Pool: p, Up: upstream.NewManager(upstream.DefaultTimeouts()), Settings: st, DefaultRealm: "other"}
	info := &Info{Chat: h, Pool: p}
	mux := http.NewServeMux()
	mux.Handle("/v1/chat/completions", h)
	info.Register(mux)
	root := PinnedRoutes(p, mux)

	callModels := func(path string, hdrs map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+key.Key)
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		root.ServeHTTP(w, req)
		return w
	}

	// 1. Bound key gets ONLY zako models, even when attempting to override via ?realm= or X-Realm.
	for _, tc := range []struct {
		path string
		hdrs map[string]string
	}{
		{"/v1/models", nil},
		{"/v1/models?realm=other", nil},
		{"/v1/models?realm=all", nil},
		{"/v1/models", map[string]string{"X-Realm": "other"}},
		{"/v1/models", map[string]string{"X-Realm": "intl"}},
	} {
		w := callModels(tc.path, tc.hdrs)
		if w.Code != http.StatusOK {
			t.Fatalf("%s (%v) status=%d: %s", tc.path, tc.hdrs, w.Code, w.Body.String())
		}
		body := w.Body.String()
		if !strings.Contains(body, `"zako-pro"`) || strings.Contains(body, `"other-secret-model"`) || !strings.Contains(body, `"realm":"zako"`) {
			t.Fatalf("%s (%v) leaked wrong channel models: %s", tc.path, tc.hdrs, body)
		}
	}

	// 2. Pinned route pointing to an account in another channel is rejected with 403.
	if w := callModels("/u/cc-other/v1/models", nil); w.Code != http.StatusForbidden {
		t.Fatalf("cross-realm pinned /v1/models expected 403, got %d: %s", w.Code, w.Body.String())
	}

	// 3. Disabled bound custom channel returns empty model list (never leaks another channel).
	if _, err := st.SaveCustomChannel(settings.CustomChannel{ID: "zako", Name: "Zako", Enabled: false}, true); err != nil {
		t.Fatal(err)
	}
	w := callModels("/v1/models?realm=other", nil)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"zako-pro"`) || strings.Contains(w.Body.String(), `"other-secret-model"`) {
		t.Fatalf("disabled bound channel should return empty data, got %d: %s", w.Code, w.Body.String())
	}

	// 4. Deleted bound custom channel MUST return 403 on both /v1/models and /v1/chat/completions (never fall through).
	if err := st.DeleteCustomChannel("zako"); err != nil {
		t.Fatal(err)
	}
	if w := callModels("/v1/models?realm=other", map[string]string{"X-Realm": "other"}); w.Code != http.StatusForbidden {
		t.Fatalf("deleted bound channel /v1/models expected 403, got %d: %s", w.Code, w.Body.String())
	}
	chatReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions?realm=other",
		strings.NewReader(`{"model":"other-secret-model","messages":[{"role":"user","content":"hi"}]}`))
	chatReq.Header.Set("Authorization", "Bearer "+key.Key)
	chatReq.Header.Set("X-Realm", "other")
	wChat := httptest.NewRecorder()
	root.ServeHTTP(wChat, chatReq)
	if wChat.Code != http.StatusForbidden {
		t.Fatalf("deleted bound channel /v1/chat/completions expected 403, got %d: %s", wChat.Code, wChat.Body.String())
	}
}
