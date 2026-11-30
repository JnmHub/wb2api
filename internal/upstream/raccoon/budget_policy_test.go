package raccoon

import (
	"encoding/json"
	"testing"

	"wb2api/internal/jsonx"
)

func parseTestObj(t *testing.T, s string) *jsonx.Obj {
	t.Helper()
	o, err := jsonx.UnmarshalObj([]byte(s))
	if err != nil {
		t.Fatalf("UnmarshalObj(%s): %v", s, err)
	}
	return o
}

func decodeOutbound(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal outbound: %v", err)
	}
	return m
}

func TestPrepareBodyWithOptions_RaccoonDeepSeekBudgetPolicy(t *testing.T) {
	policy := BudgetPolicy{MinMaxTokens: 32768, DefaultLowEffort: true}
	model := "sn-deepseek-v4-1-flash-1017"

	t.Run("raises small max_tokens and injects low effort when thinking unspecified", func(t *testing.T) {
		src := parseTestObj(t, `{"model":"deepseek-v4.1-flash-1017","max_tokens":4200,"messages":[{"role":"user","content":"hi"}]}`)
		raw, _, err := PrepareBodyWithOptions(src, model, 0, policy)
		if err != nil {
			t.Fatalf("PrepareBodyWithOptions: %v", err)
		}
		got := decodeOutbound(t, raw)
		if got["max_tokens"] != float64(32768) {
			t.Fatalf("max_tokens = %v, want 32768", got["max_tokens"])
		}
		if got["reasoning_effort"] != "low" {
			t.Fatalf("reasoning_effort = %v, want low", got["reasoning_effort"])
		}
		// Must not mutate caller payload.
		if orig, ok := positiveIntField(src, "max_tokens"); !ok || orig != 4200 {
			t.Fatalf("caller payload mutated: max_tokens=%v", orig)
		}
		if src.Has("reasoning_effort") {
			t.Fatalf("caller payload mutated with reasoning_effort")
		}
	})

	t.Run("raises small max_completion_tokens without adding duplicate max_tokens", func(t *testing.T) {
		src := parseTestObj(t, `{"model":"deepseek-v4.1-flash-1017","max_completion_tokens":1500,"messages":[{"role":"user","content":"hi"}]}`)
		raw, _, err := PrepareBodyWithOptions(src, model, 0, policy)
		if err != nil {
			t.Fatalf("PrepareBodyWithOptions: %v", err)
		}
		got := decodeOutbound(t, raw)
		if got["max_completion_tokens"] != float64(32768) {
			t.Fatalf("max_completion_tokens = %v, want 32768", got["max_completion_tokens"])
		}
		if _, exists := got["max_tokens"]; exists {
			t.Fatalf("unexpected max_tokens added alongside max_completion_tokens")
		}
		if got["reasoning_effort"] != "low" {
			t.Fatalf("reasoning_effort = %v, want low", got["reasoning_effort"])
		}
	})

	t.Run("raises both max_tokens and max_completion_tokens if both below floor", func(t *testing.T) {
		src := parseTestObj(t, `{"max_tokens":4200,"max_completion_tokens":2048,"messages":[{"role":"user","content":"hi"}]}`)
		raw, _, err := PrepareBodyWithOptions(src, model, 0, policy)
		if err != nil {
			t.Fatalf("PrepareBodyWithOptions: %v", err)
		}
		got := decodeOutbound(t, raw)
		if got["max_tokens"] != float64(32768) || got["max_completion_tokens"] != float64(32768) {
			t.Fatalf("got max_tokens=%v max_completion_tokens=%v, want both 32768", got["max_tokens"], got["max_completion_tokens"])
		}
	})

	t.Run("sets default max_tokens when omitted without injecting low effort", func(t *testing.T) {
		src := parseTestObj(t, `{"messages":[{"role":"user","content":"hi"}]}`)
		raw, _, err := PrepareBodyWithOptions(src, model, 0, policy)
		if err != nil {
			t.Fatalf("PrepareBodyWithOptions: %v", err)
		}
		got := decodeOutbound(t, raw)
		if got["max_tokens"] != float64(32768) {
			t.Fatalf("max_tokens = %v, want 32768", got["max_tokens"])
		}
		if _, exists := got["reasoning_effort"]; exists {
			t.Fatalf("reasoning_effort should stay omitted when caller omitted max_tokens, got %v", got["reasoning_effort"])
		}
	})

	t.Run("preserves large max_tokens and does not inject low effort", func(t *testing.T) {
		src := parseTestObj(t, `{"max_tokens":65536,"messages":[{"role":"user","content":"hi"}]}`)
		raw, _, err := PrepareBodyWithOptions(src, model, 0, policy)
		if err != nil {
			t.Fatalf("PrepareBodyWithOptions: %v", err)
		}
		got := decodeOutbound(t, raw)
		if got["max_tokens"] != float64(65536) {
			t.Fatalf("max_tokens = %v, want 65536", got["max_tokens"])
		}
		if _, exists := got["reasoning_effort"]; exists {
			t.Fatalf("reasoning_effort should stay omitted for large max_tokens, got %v", got["reasoning_effort"])
		}
	})

	t.Run("preserves explicit reasoning_effort high and off", func(t *testing.T) {
		srcHigh := parseTestObj(t, `{"max_tokens":4200,"reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`)
		rawHigh, _, err := PrepareBodyWithOptions(srcHigh, model, 0, policy)
		if err != nil {
			t.Fatalf("PrepareBodyWithOptions high: %v", err)
		}
		gotHigh := decodeOutbound(t, rawHigh)
		if gotHigh["max_tokens"] != float64(32768) || gotHigh["reasoning_effort"] != "high" {
			t.Fatalf("high effort overwritten: %v", gotHigh)
		}

		srcOff := parseTestObj(t, `{"max_tokens":4200,"reasoning_effort":"off","messages":[{"role":"user","content":"hi"}]}`)
		rawOff, _, err := PrepareBodyWithOptions(srcOff, model, 0, policy)
		if err != nil {
			t.Fatalf("PrepareBodyWithOptions off: %v", err)
		}
		gotOff := decodeOutbound(t, rawOff)
		if gotOff["max_tokens"] != float64(32768) {
			t.Fatalf("max_tokens = %v, want 32768", gotOff["max_tokens"])
		}
		if _, exists := gotOff["reasoning_effort"]; exists {
			t.Fatalf("off should remain thinking.type=disabled, not reasoning_effort=%v", gotOff["reasoning_effort"])
		}
		th, _ := gotOff["thinking"].(map[string]any)
		if th["type"] != "disabled" {
			t.Fatalf("thinking = %v, want disabled", th)
		}
	})

	t.Run("does not touch non-deepseek raccoon models", func(t *testing.T) {
		src := parseTestObj(t, `{"max_tokens":4200,"messages":[{"role":"user","content":"hi"}]}`)
		raw, _, err := PrepareBodyWithOptions(src, "sn-kimi-k3-1-pro", 0, policy)
		if err != nil {
			t.Fatalf("PrepareBodyWithOptions kimi: %v", err)
		}
		got := decodeOutbound(t, raw)
		if got["max_tokens"] != float64(4200) {
			t.Fatalf("non-deepseek max_tokens = %v, want 4200", got["max_tokens"])
		}
		if _, exists := got["reasoning_effort"]; exists {
			t.Fatalf("non-deepseek reasoning_effort should stay unset, got %v", got["reasoning_effort"])
		}
	})

	t.Run("disabled policy leaves body untouched", func(t *testing.T) {
		src := parseTestObj(t, `{"max_tokens":4200,"messages":[{"role":"user","content":"hi"}]}`)
		raw, _, err := PrepareBodyWithOptions(src, model, 0, BudgetPolicy{MinMaxTokens: 0, DefaultLowEffort: false})
		if err != nil {
			t.Fatalf("PrepareBodyWithOptions disabled: %v", err)
		}
		got := decodeOutbound(t, raw)
		if got["max_tokens"] != float64(4200) {
			t.Fatalf("disabled policy max_tokens = %v, want 4200", got["max_tokens"])
		}
		if _, exists := got["reasoning_effort"]; exists {
			t.Fatalf("disabled policy reasoning_effort = %v, want unset", got["reasoning_effort"])
		}
	})
}
