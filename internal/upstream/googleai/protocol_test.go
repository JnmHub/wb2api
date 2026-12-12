package googleai

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"wb2api/internal/jsonx"
	"wb2api/internal/upstream/chathistory"
)

func TestPrepareBodyUsesInteractionsPerUserQuotaShape(t *testing.T) {
	payload, err := jsonx.UnmarshalObj([]byte(`{
		"messages":[
			{"role":"system","content":"system prompt"},
			{"role":"user","content":"hello"}
		],
		"temperature":0.4,
		"max_completion_tokens":123,
		"stream":true
	}`))
	if err != nil {
		t.Fatal(err)
	}
	body, removed, err := PrepareBody(payload, "gemini-4-hydrogen", chathistory.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if removed != 0 {
		t.Fatalf("removed tokens = %d, want 0", removed)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got["model"] != "gemini-4-hydrogen" || got["stream"] != true || got["store"] != false {
		t.Fatalf("Interactions envelope mismatch: %s", body)
	}
	if got["system_instruction"] != "system prompt" {
		t.Fatalf("system_instruction = %#v", got["system_instruction"])
	}
	cfg, ok := got["generation_config"].(map[string]any)
	if !ok || cfg["thinking_summaries"] != "auto" || cfg["max_output_tokens"] != float64(123) || cfg["temperature"] != 0.4 {
		t.Fatalf("generation_config = %#v", got["generation_config"])
	}
}

func TestContinueStreamResumesRequiresContinuation(t *testing.T) {
	first := "data: {\"event_type\":\"interaction.completed\",\"interaction\":{\"status\":\"requires_continuation\",\"continuation_token\":\"next-token\"}}\n\n"
	second := "data: {\"event_type\":\"interaction.completed\",\"interaction\":{\"status\":\"completed\"}}\n\n"
	called := false
	stream := ContinueStream(io.NopCloser(strings.NewReader(first)), func(token string) (io.ReadCloser, error) {
		called = true
		if token != "next-token" {
			t.Fatalf("continuation token = %q", token)
		}
		return io.NopCloser(strings.NewReader(second)), nil
	})
	defer stream.Close()
	var got strings.Builder
	buffer := make([]byte, 7)
	for {
		n, err := stream.Read(buffer)
		got.Write(buffer[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if !called || got.String() != first+second {
		t.Fatalf("continued=%t, stream=%q", called, got.String())
	}
}

func TestContinueStreamStatusCheckpoint(t *testing.T) {
	const checkpoint = `data: {"event_type":"interaction.status_update","status":"in_progress","continuation_token":"a"}` + "\n\n"
	const terminal = `data: {"event_type":"interaction.completed","interaction":{"status":"completed"}}` + "\n\n"
	const request = `data: {"event_type":"interaction.completed","interaction":{"status":"requires_continuation"}}` + "\n\n"
	const tool = `data: {"event_type":"step.start","index":1,"step":{"type":"function_call"}}` + "\n\n"
	const output = `data: {"event_type":"step.delta","delta":{"type":"text","text":"sent"}}` + "\n\n"
	for _, tc := range []struct {
		name, first, more string
		calls             int
		fail              bool
	}{
		{"drop", checkpoint, terminal, 1, false}, {"prior token", checkpoint + request, terminal, 1, false},
		{"delivered content", checkpoint + output, terminal, 0, true}, {"unfinished tool", tool + checkpoint, terminal, 0, true},
		{"no progress", checkpoint, "", 4, true}, {"same token", checkpoint, checkpoint + request, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			s := ContinueStream(io.NopCloser(strings.NewReader(tc.first)), func(token string) (io.ReadCloser, error) {
				calls++
				if token != "a" || calls > tc.calls {
					t.Fatalf("unexpected resume %d at %q", calls, token)
				}
				return io.NopCloser(strings.NewReader(tc.more)), nil
			})
			defer s.Close()
			got, err := io.ReadAll(s)
			if (err != nil) != tc.fail || calls != tc.calls || (!tc.fail && string(got) != tc.first+tc.more) {
				t.Fatalf("calls=%d err=%v data=%s", calls, err, got)
			}
		})
	}
}

func TestContinueStreamRejectsMissingToken(t *testing.T) {
	first := "data: {\"event_type\":\"interaction.completed\",\"interaction\":{\"status\":\"requires_continuation\"}}\n\n"
	stream := ContinueStream(io.NopCloser(strings.NewReader(first)), func(string) (io.ReadCloser, error) {
		t.Fatal("continuation callback should not run without a token")
		return nil, nil
	})
	defer stream.Close()
	if _, err := io.ReadAll(stream); err == nil {
		t.Fatal("missing continuation token was accepted")
	}
}

func TestInteractionsStreamAdapterEmitsOpenAICompletion(t *testing.T) {
	source := strings.Join([]string{
		`data: {"event_type":"interaction.created","interaction":{"id":"int-1"}}`,
		`data: {"event_type":"step.start","index":0,"step":{"type":"model_output","content":[]}}`,
		`data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"hello"}}`,
		`data: {"event_type":"step.stop","index":0}`,
		`data: {"event_type":"interaction.completed","interaction":{"id":"int-1","status":"completed","usage":{"total_input_tokens":2,"total_output_tokens":3,"total_tokens":5}}}`,
		"",
	}, "\n")
	got, err := io.ReadAll(NewStreamAdapter(strings.NewReader(source), "gemini-4-hydrogen"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"id":"int-1"`, `"content":"hello"`, `"finish_reason":"stop"`, `"total_tokens":5`, "data: [DONE]"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("adapted SSE missing %q: %s", want, got)
		}
	}
}

func TestClassifyGoogleQuotaAndBurst(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	burst := Classify(http.StatusTooManyRequests, "12", []byte(`{"error":{"message":"rate limited"}}`), now)
	if burst.Class != ClassBurst || burst.Wait != 12*time.Second {
		t.Fatalf("burst verdict = %#v", burst)
	}
	allowance := Classify(http.StatusTooManyRequests, "", []byte(`{"error":{"message":"reached your monthly allowance"}}`), now)
	if allowance.Class != ClassAllowance {
		t.Fatalf("allowance verdict = %#v", allowance)
	}
}
