package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"wb2api/internal/realm"
)

// The frames below are the literal ones the live upstream sent on 2026-11-29.
const (
	livePaddingFrame = "data: {\"id\":\"1a65\",\"object\":\"chat.completion.chunk\",\"created\":1795955984,\"model\":\"mistral-small-latest\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"1\"},\"finish_reason\":null}],\"p\":\"abcdefghijk\"}\n"
	liveTypedFrame   = "data: {\"id\":\"05ca\",\"object\":\"chat.completion.chunk\",\"model\":\"zai-glm-5-3\",\"choices\":[{\"index\":0,\"delta\":{\"index\":0,\"content\":[{\"type\":\"thinking\",\"thinking\":\"先想\"},{\"type\":\"text\",\"text\":\"answer\"}]},\"finish_reason\":null}],\"p\":\"xyz\"}\n"
	liveUsageFrame   = "data: {\"id\":\"ffaa\",\"model\":\"zai-glm-5-3\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":17,\"completion_tokens\":26,\"total_tokens\":43},\"p\":\"abcdefghijklm\"}\n"
)

func decodeFrame(t *testing.T, line []byte) map[string]any {
	t.Helper()
	text := string(line)
	if !strings.HasPrefix(text, "data: ") {
		t.Fatalf("frame lost its SSE prefix: %q", text)
	}
	text = strings.TrimSpace(strings.TrimPrefix(text, "data: "))
	var top map[string]any
	if err := json.Unmarshal([]byte(text), &top); err != nil {
		t.Fatalf("frame is not JSON: %v (%s)", err, text)
	}
	return top
}

func firstDelta(t *testing.T, top map[string]any) map[string]any {
	t.Helper()
	choices, ok := top["choices"].([]any)
	if !ok || len(choices) == 0 {
		t.Fatalf("no choices: %v", top)
	}
	choice, ok := choices[0].(map[string]any)
	if !ok {
		t.Fatalf("choice is not an object: %v", choices[0])
	}
	delta, ok := choice["delta"].(map[string]any)
	if !ok {
		t.Fatalf("no delta: %v", choice)
	}
	return delta
}

func TestMistralStreamDropsPaddingField(t *testing.T) {
	out := mistralRewriteFrame([]byte(livePaddingFrame))
	top := decodeFrame(t, out)
	if _, padded := top["p"]; padded {
		t.Fatalf("padding field survived: %s", out)
	}
	if got := firstDelta(t, top)["content"]; got != "1" {
		t.Fatalf("content = %v, want 1", got)
	}
}

func TestMistralStreamFlattensTypedContentArray(t *testing.T) {
	top := decodeFrame(t, mistralRewriteFrame([]byte(liveTypedFrame)))
	delta := firstDelta(t, top)
	content, isString := delta["content"].(string)
	if !isString {
		t.Fatalf("content must be a string after flattening, got %T", delta["content"])
	}
	if content != "answer" {
		t.Fatalf("content = %q, want answer", content)
	}
	if delta["reasoning_content"] != "先想" {
		t.Fatalf("reasoning_content = %v, want 先想", delta["reasoning_content"])
	}
}

func TestMistralStreamKeepsUsageAndFinish(t *testing.T) {
	top := decodeFrame(t, mistralRewriteFrame([]byte(liveUsageFrame)))
	usage, ok := top["usage"].(map[string]any)
	if !ok || usage["completion_tokens"] != float64(26) {
		t.Fatalf("usage lost: %v", top["usage"])
	}
	choice := top["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "stop" {
		t.Fatalf("finish_reason = %v, want stop", choice["finish_reason"])
	}
	if _, padded := top["p"]; padded {
		t.Fatal("padding field survived on the final frame")
	}
}

func TestMistralStreamKeepsUnknownFrames(t *testing.T) {
	for _, line := range []string{
		"data: [DONE]\n",
		"\n",
		": keep-alive\n",
		"data: not-json\n",
	} {
		if got := string(mistralRewriteFrame([]byte(line))); got != line {
			t.Fatalf("frame %q rewritten to %q", line, got)
		}
	}
}

func TestMistralStreamBodyOnlyWrapsTheChannel(t *testing.T) {
	if _, ok := mistralStreamBody(&request{realm: realm.Mistral}, strings.NewReader("")).(*mistralStream); !ok {
		t.Fatal("mistral must be wrapped")
	}
	if _, ok := mistralStreamBody(&request{realm: realm.Intl}, strings.NewReader("")).(*mistralStream); ok {
		t.Fatal("intl must pass through unchanged")
	}
	if _, ok := mistralStreamBody(&request{}, strings.NewReader("")).(*mistralStream); ok {
		t.Fatal("a request with no realm must pass through unchanged")
	}
}

func TestMistralStreamReadsTheWholeFrame(t *testing.T) {
	src := livePaddingFrame + liveTypedFrame + liveUsageFrame + "data: [DONE]\n\n"
	body := mistralStreamBody(&request{realm: realm.Mistral}, strings.NewReader(src))
	var got strings.Builder
	buf := make([]byte, 7) // deliberately smaller than a frame
	for {
		n, err := body.Read(buf)
		got.Write(buf[:n])
		if err != nil {
			break
		}
	}
	lines := strings.Split(strings.TrimRight(got.String(), "\n"), "\n")
	var data []string
	for _, line := range lines {
		if strings.HasPrefix(line, "data: ") {
			data = append(data, line)
		}
	}
	if len(data) != 4 {
		t.Fatalf("forwarded %d data lines, want 4: %q", len(data), got.String())
	}
	if data[3] != "data: [DONE]" {
		t.Fatalf("terminator = %q", data[3])
	}
}
