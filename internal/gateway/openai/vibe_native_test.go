package openai

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"wb2api/internal/jsonx"
	"wb2api/internal/upstream/mistral"
)

func TestVibeImageBudget(t *testing.T) {
	for _, tc := range []struct {
		model string
		limit int
	}{
		{"mistral-medium-3.5", 8},
		{"deepseek-v4-1-flash-1017", 20},
		{"mistral-vibe/mistral-large-4-0", 100},
	} {
		for _, native := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/native=%t", tc.model, native), func(t *testing.T) {
				var parts []any
				for i := 0; i <= tc.limit; i++ {
					data := fmt.Sprintf("%04d", i)
					if native {
						parts = append(parts, map[string]any{"type": "image", "source": map[string]string{"type": "base64", "media_type": "image/png", "data": data}})
					} else {
						parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]string{"url": "data:image/png;base64," + data}})
					}
				}
				last := map[string]any{"role": "tool", "tool_call_id": "call-1", "content": parts[tc.limit:]}
				if native {
					last = map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "call-1", "content": parts[tc.limit:]}}}
				}
				input, _ := json.Marshal(map[string]any{"model": tc.model, "messages": []any{map[string]any{"role": "user", "content": parts[:tc.limit]}, last}})
				doc, err := jsonx.UnmarshalObj(input)
				if err != nil {
					t.Fatal(err)
				}
				q := &request{payload: doc, model: tc.model}
				if native {
					q.vibeMessages = input
				}
				out, err := vibeBody(q)
				if err != nil {
					t.Fatal(err)
				}
				got, err := jsonx.UnmarshalObj(out)
				if err != nil {
					t.Fatal(err)
				}
				messages, _ := got.Arr("messages")
				original, _ := doc.Arr("messages")
				if mistral.CountImages(messages) != tc.limit || mistral.CountImages(original) != tc.limit+1 || strings.Contains(string(out), "0000") || !strings.Contains(string(out), fmt.Sprintf("%04d", tc.limit)) || !strings.Contains(string(out), "call-1") || !strings.Contains(string(out), "image omitted") {
					t.Fatalf("incorrect trimming: %.500s", out)
				}
			})
		}
	}
}

func TestVibeNativeUsage(t *testing.T) {
	const usage = `"usage":{"input_tokens":11,"output_tokens":5,"cache_read_input_tokens":7,"cache_creation_input_tokens":2}`
	for _, stream := range []bool{false, true} {
		body := `{"type":"message",` + usage + `}`
		if stream {
			body = "event: message_delta\r\ndata: {\"type\":\"message_delta\"," + usage + "}\r\n\r\ndata: {\"type\":\"message_stop\"}\n\n"
		}
		w := httptest.NewRecorder()
		ev := UsageEvent{Outcome: "completed"}
		if err := relayVibe(w, strings.NewReader(body), stream, &ev); err != nil || w.Body.String() != body {
			t.Fatalf("relay changed payload: %v %q", err, w.Body)
		}
		var u struct {
			Prompt  int `json:"prompt_tokens"`
			Total   int `json:"total_tokens"`
			Details struct {
				Cached int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		}
		if err := json.Unmarshal(ev.Usage, &u); err != nil || u.Prompt != 20 || u.Total != 25 || u.Details.Cached != 7 {
			t.Fatalf("invalid usage: %s %v", ev.Usage, err)
		}
	}
	ev := UsageEvent{Outcome: "completed"}
	if err := relayVibe(httptest.NewRecorder(), strings.NewReader("data: {\"type\":\"message_start\"}\n\n"), true, &ev); err == nil {
		t.Fatal("truncated stream counted as completed")
	}
}
