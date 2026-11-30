package openai

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/raccoon"
)

func TestDeepSeekReasoningStreamPreservesOtherChoicesAndTerminalFrames(t *testing.T) {
	const native = "data: {\"choices\":[{\"index\":2,\"delta\":{\"content\":\"<think\"}},{\"index\":7,\"delta\":{\"content\":\"另外的答案\"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":2,\"delta\":{\"content\":\"ing>私下核对</thinking>正文\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"total_tokens\":9}}\n\n" +
		"data: [DONE]\n\n"
	q := &request{r: httptest.NewRequest("POST", "/v1/chat/completions", nil), model: "deepseek-v4.1-flash"}
	b, err := io.ReadAll(deepSeekReasoningBody(q, strings.NewReader(native)))
	if err != nil {
		t.Fatal(err)
	}
	frames := chatSSEPayloads(t, b)
	if len(frames) != 4 || string(frames[3]) != "[DONE]" {
		t.Fatalf("unexpected terminal frames: %s", b)
	}
	for i, want := range []struct {
		index           int
		body, reasoning string
	}{{7, "另外的答案", ""}, {2, "正文", "私下核对"}} {
		c, ok := parseChunk(frames[i])
		if !ok || len(c.choices) != 1 {
			t.Fatalf("expected one choice in frame %d: %s", i, frames[i])
		}
		var index int
		if err := json.Unmarshal(c.choices[0]["index"], &index); err != nil || index != want.index ||
			c.content(0) != want.body || c.reasoning(0) != want.reasoning {
			t.Fatalf("unexpected frame %d: %s", i, frames[i])
		}
	}
	if string(frames[2]) != "{\"choices\":[],\"usage\":{\"total_tokens\":9}}" {
		t.Fatalf("usage frame was changed: %s", frames[2])
	}
}

func TestDeepSeekInlineReasoningRegressions(t *testing.T) {
	for _, tc := range []struct {
		name, input, content, reasoning string
	}{
		{
			name:      "opening thinking tag missing angle bracket",
			input:     "<thinkingThe model checks the data🔍</thinking>答案。",
			content:   "答案。",
			reasoning: "The model checks the data🔍",
		},
		{
			name:      "repeated blocks after visible text",
			input:     "进展。<thinking>内部检索🔍</thinking>完成。<thinking> </thinking><thinking>内部核对</thinking>结果。",
			content:   "进展。完成。结果。",
			reasoning: "内部检索🔍内部核对",
		},
		{
			name:    "literal tags in fenced and inline code",
			input:   "代码：\x60<thinking>示例</thinking>\x60。\n\n\x60\x60\x60xml\n<thinking>保留🧩</thinking>\n\x60\x60\x60\n完成。",
			content: "代码：\x60<thinking>示例</thinking>\x60。\n\n\x60\x60\x60xml\n<thinking>保留🧩</thinking>\n\x60\x60\x60\n完成。",
		},
		{
			name:    "literal XML element and escaped opening",
			input:   "<thinkingType mode=\"demo\">示例</thinkingType>\\<thinking>和波浪围栏：\n~~~xml\n<thinking>示例</thinking>\n~~~\n。",
			content: "<thinkingType mode=\"demo\">示例</thinkingType>\\<thinking>和波浪围栏：\n~~~xml\n<thinking>示例</thinking>\n~~~\n。",
		},
		{
			name:      "nested blocks and unfinished marker",
			input:     "<thinking>甲<think>乙</think>丙</thinking>答案。<thinking",
			content:   "答案。",
			reasoning: "甲乙丙",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, framing := range []string{"single", "one rune per chunk"} {
				t.Run(framing, func(t *testing.T) {
					var parser codeArtsInlineReasoning
					var content, reasoning strings.Builder
					push := func(chunk string, finish bool) {
						answer, thought := parser.split(chunk, finish)
						content.WriteString(answer)
						reasoning.WriteString(thought)
					}

					if framing == "single" {
						push(tc.input, false)
					} else {
						for _, char := range tc.input {
							push(string(char), false)
						}
					}
					push("", true)
					if content.String() != tc.content || reasoning.String() != tc.reasoning {
						t.Fatalf("content = %q, reasoning = %q; want content %q, reasoning %q",
							content.String(), reasoning.String(), tc.content, tc.reasoning)
					}
				})
			}
		})
	}
}

func TestDeepSeekInlineReasoningRaccoonChat(t *testing.T) {
	for _, model := range []string{"deepseek-v4.1-flash-1017", raccoon.ProbeModel} {
		t.Run(model, func(t *testing.T) {
			for _, stream := range []bool{true, false} {
				t.Run(fmt.Sprintf("stream_%t", stream), func(t *testing.T) {
					up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path != raccoon.ChatPath {
							t.Errorf("upstream path = %q; want %q", r.URL.Path, raccoon.ChatPath)
						}
						w.Header().Set("Content-Type", "text/event-stream")
						for _, delta := range []string{
							"{\"role\":\"assistant\",\"reasoning_content\":\"第一段💭\"}",
							"{\"content\":\"已查目录。<thi\"}",
							"{\"content\":\"nking>核对结果🔎</thinking>请查收。\"}",
						} {
							fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":%s}]}\n\n", delta)
							w.(http.Flusher).Flush()
						}
						fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
						fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":4,\"total_tokens\":12}}\n\n")
						fmt.Fprint(w, "data: [DONE]\n\n")
					})
					e := newEnv(t, up, 0, "")
					e.h.FirstOutputTimeout = time.Second
					e.h.Pool = pool.New([]*accounts.Record{raccoonAccount("reasoning-fixture", raccoon.ProbeModel)})
					body := fmt.Sprintf("{\"model\":%q,\"stream\":%t,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream_options\":{\"include_usage\":true}}", model, stream)
					resp := e.post(t, body, map[string]string{"X-Realm": realm.Raccoon})
					defer resp.Body.Close()
					raw, err := io.ReadAll(resp.Body)
					if err != nil {
						t.Fatal(err)
					}
					if resp.StatusCode != http.StatusOK {
						t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
					}
					got := readInlineReasoningReply(t, raw, stream)
					if got.content != "已查目录。请查收。" || got.reasoning != "第一段💭核对结果🔎" ||
						got.finish != "stop" || got.done != stream || got.err != "" || got.totalTokens != 12 {
						t.Fatalf("unexpected Chat Completions fields: %+v", got)
					}
				})
			}
		})
	}
}
