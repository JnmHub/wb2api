package mistral

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"wb2api/internal/jsonx"
)

func TestNormalizeBodySanitizes422CulpritsAndPreservesSafeFields(t *testing.T) {
	raw := `{
		"model": "deepseek-v4-1-flash-1017",
		"stream": true,
		"stream_options": {"include_usage": true},
		"prompt_cache_key": "cache-key-abc",
		"metadata": {"trace": "t-1"},
		"logprobs": true,
		"top_logprobs": 2,
		"max_tokens": 2048,
		"max_completion_tokens": 4096,
		"reasoning_effort": "high",
		"reasoningEffort": "low",
		"seed": 42,
		"service_tier": "default",
		"user": "u-1",
		"store": true,
		"logit_bias": {"1": -100},
		"include_reasoning": true,
		"usage": {"include": true},
		"mistral_scope": "vibe",
		"prompt_cache_retention": "24h",
		"modalities": ["text"],
		"audio": {"voice": "alloy"},
		"prediction": {"type": "content", "content": "hi"},
		"web_search_options": {"search_context_size": "low"},
		"verbosity": "low",
		"include": ["reasoning.encrypted_content"],
		"truncation": "auto",
		"thinking": {"type": "enabled"},
		"reasoning": {"effort": "low"},
		"enable_thinking": true,
		"messages": [
			{
				"role": "developer",
				"content": "be concise",
				"cache_control": {"type": "ephemeral"}
			},
			{
				"role": "assistant",
				"content": "hello",
				"reasoning_content": "chain of thought",
				"reasoning": "old thought",
				"reasoning_details": [{"type": "thinking"}],
				"refusal": null,
				"annotations": [],
				"parsed": {"k": "v"}
			},
			{
				"role": "user",
				"content": [
					{
						"type": "text",
						"text": "check this",
						"cache_control": {"type": "ephemeral"}
					},
					{
						"type": "thinking",
						"thinking": [
							{"type": "text", "text": "step", "cache_control": {"type": "ephemeral"}}
						],
						"cache_control": {"type": "ephemeral"}
					}
				]
			}
		],
		"tools": [
			{
				"type": "function",
				"cache_control": {"type": "ephemeral"},
				"function": {
					"name": "set_cache",
					"strict": true,
					"cache_control": {"type": "ephemeral"},
					"parameters": {
						"type": "object",
						"properties": {
							"cache_control": {"type": "string"}
						}
					}
				}
			}
		]
	}`

	payload, err := jsonx.UnmarshalObj([]byte(raw))
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	before, err := jsonx.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal before: %v", err)
	}

	out := NormalizeBody(payload, "deepseek-v4-1-flash-1017")
	afterInput, err := jsonx.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal after: %v", err)
	}
	if !bytes.Equal(before, afterInput) {
		t.Fatalf("NormalizeBody mutated caller payload!\nbefore: %s\nafter:  %s", before, afterInput)
	}

	// Alias collisions: canonical kept, alias ALWAYS deleted.
	if out.Has("max_completion_tokens") {
		t.Fatal("max_completion_tokens must be deleted even when max_tokens is present")
	}
	if got := out.Get("max_tokens"); got != json.Number("2048") {
		t.Fatalf("max_tokens = %#v, want 2048", got)
	}
	if out.Has("reasoningEffort") {
		t.Fatal("reasoningEffort must be deleted even when reasoning_effort is present")
	}
	if got, _ := out.Str("reasoning_effort"); got != "high" {
		t.Fatalf("reasoning_effort = %q, want high", got)
	}
	if out.Has("seed") {
		t.Fatal("seed must be deleted after mapping to random_seed")
	}
	if got := out.Get("random_seed"); got != json.Number("42") {
		t.Fatalf("random_seed = %#v, want 42", got)
	}

	// service_tier: "default" must be deleted.
	if out.Has("service_tier") {
		t.Fatalf("service_tier default should be deleted, got %#v", out.Get("service_tier"))
	}

	// Forbidden top-level keys must be deleted.
	for _, k := range forbiddenTopLevelKeys {
		if out.Has(k) {
			t.Fatalf("forbidden top-level key %q was not stripped", k)
		}
	}

	// Live-verified safe OpenAI fields MUST be preserved.
	if !out.Has("stream_options") {
		t.Fatal("stream_options must be preserved")
	}
	if got, _ := out.Str("prompt_cache_key"); got != "cache-key-abc" {
		t.Fatalf("prompt_cache_key = %q, want cache-key-abc", got)
	}
	if !out.Has("metadata") || !out.Has("logprobs") || !out.Has("top_logprobs") {
		t.Fatal("metadata / logprobs / top_logprobs must be preserved")
	}

	// Messages sanitized properly.
	msgs, ok := out.Arr("messages")
	if !ok || len(msgs) != 3 {
		t.Fatalf("messages len = %d, want 3", len(msgs))
	}
	m0 := msgs[0].(*jsonx.Obj)
	if role, _ := m0.Str("role"); role != "system" {
		t.Fatalf("developer role = %q, want system", role)
	}
	if m0.Has("cache_control") {
		t.Fatal("messages[0].cache_control must be stripped")
	}
	m1 := msgs[1].(*jsonx.Obj)
	for _, k := range forbiddenMessageKeys {
		if m1.Has(k) {
			t.Fatalf("messages[1].%s must be stripped", k)
		}
	}
	m2 := msgs[2].(*jsonx.Obj)
	parts, _ := m2.Arr("content")
	if parts[0].(*jsonx.Obj).Has("cache_control") {
		t.Fatal("messages[2].content[0].cache_control must be stripped")
	}
	p1 := parts[1].(*jsonx.Obj)
	if p1.Has("cache_control") {
		t.Fatal("messages[2].content[1].cache_control must be stripped")
	}
	nestedThinking, _ := p1.Arr("thinking")
	if nestedThinking[0].(*jsonx.Obj).Has("cache_control") {
		t.Fatal("messages[2].content[1].thinking[0].cache_control must be stripped")
	}

	// Tools: cache_control stripped on tool and function, strict & parameters preserved.
	tools, ok := out.Arr("tools")
	if !ok || len(tools) != 1 {
		t.Fatalf("tools len = %d, want 1", len(tools))
	}
	t0 := tools[0].(*jsonx.Obj)
	if t0.Has("cache_control") {
		t.Fatal("tools[0].cache_control must be stripped")
	}
	fn, _ := t0.Obj("function")
	if fn.Has("cache_control") {
		t.Fatal("tools[0].function.cache_control must be stripped")
	}
	if strict, _ := fn.Get("strict").(bool); !strict {
		t.Fatal("tools[0].function.strict must be preserved")
	}
	params, _ := fn.Obj("parameters")
	props, _ := params.Obj("properties")
	if !props.Has("cache_control") {
		t.Fatal("tools[0].function.parameters.properties.cache_control (user schema) must NOT be touched")
	}
}

func TestNormalizeBodyServiceTierWhitelist(t *testing.T) {
	for in, want := range map[string]string{
		"auto":          "auto",
		"PRIORITY":      "priority",
		" fast ":        "fast",
		"standard_only": "standard_only",
	} {
		p := jsonx.NewObj()
		p.Set("model", "mistral-large-4")
		p.Set("service_tier", in)
		out := NormalizeBody(p, "mistral-large-4")
		if got, _ := out.Str("service_tier"); got != want {
			t.Fatalf("service_tier %q -> %q, want %q", in, got, want)
		}
	}
	for _, bad := range []any{"default", "flex", "", nil, 123} {
		p := jsonx.NewObj()
		p.Set("model", "mistral-large-4")
		p.Set("service_tier", bad)
		out := NormalizeBody(p, "mistral-large-4")
		if out.Has("service_tier") {
			t.Fatalf("service_tier %#v should be stripped, got %#v", bad, out.Get("service_tier"))
		}
	}
}

func TestNormalizeBodyReasoningObjectExtractionAndMapPayloads(t *testing.T) {
	// Also test Go-constructed map[string]any nested structures and reasoning.effort extraction.
	origMsg := map[string]any{
		"role":              "developer",
		"reasoning_content": "secret",
		"content": []any{
			map[string]any{"type": "text", "text": "hi", "cache_control": map[string]any{"type": "ephemeral"}},
		},
	}
	origTool := map[string]any{
		"type":          "function",
		"cache_control": map[string]any{"type": "ephemeral"},
		"function": map[string]any{
			"name":          "fn",
			"strict":        true,
			"cache_control": map[string]any{"type": "ephemeral"},
		},
	}
	p := jsonx.NewObj()
	p.Set("model", "zai-glm-5-3")
	p.Set("reasoning", map[string]any{"effort": "medium"})
	p.Set("max_completion_tokens", 512)
	p.Set("seed", 7)
	p.Set("random_seed", 99)
	p.Set("messages", []any{origMsg})
	p.Set("tools", []any{origTool})

	out := NormalizeBody(p, "zai-glm-5-3")

	// reasoning.effort="medium" extracted & clamped to GLM's "low"; reasoning removed.
	if out.Has("reasoning") {
		t.Fatal("reasoning object must be deleted")
	}
	if got, _ := out.Str("reasoning_effort"); got != "low" {
		t.Fatalf("reasoning_effort = %q, want low (clamped from medium)", got)
	}
	if out.Has("max_completion_tokens") || out.Get("max_tokens") != 512 {
		t.Fatalf("max_completion_tokens -> max_tokens failed: %#v", out.Get("max_tokens"))
	}
	// Existing random_seed preserved, seed removed.
	if out.Has("seed") || out.Get("random_seed") != 99 {
		t.Fatalf("random_seed = %#v, seed present = %v", out.Get("random_seed"), out.Has("seed"))
	}

	// Sanitized map[string]any without mutating originals.
	msgs, _ := out.Arr("messages")
	m0 := msgs[0].(map[string]any)
	if m0["role"] != "system" {
		t.Fatalf("role = %#v, want system", m0["role"])
	}
	if _, exists := m0["reasoning_content"]; exists {
		t.Fatal("reasoning_content must be stripped from map message")
	}
	if origMsg["role"] != "developer" || origMsg["reasoning_content"] != "secret" {
		t.Fatal("caller's original map message was mutated")
	}
	origPart := origMsg["content"].([]any)[0].(map[string]any)
	if _, exists := origPart["cache_control"]; !exists {
		t.Fatal("caller's original content part map was mutated")
	}
	cleanPart := m0["content"].([]any)[0].(map[string]any)
	if _, exists := cleanPart["cache_control"]; exists {
		t.Fatal("cache_control must be stripped from map content part")
	}

	tools, _ := out.Arr("tools")
	t0 := tools[0].(map[string]any)
	if _, exists := t0["cache_control"]; exists {
		t.Fatal("cache_control must be stripped from map tool")
	}
	fn := t0["function"].(map[string]any)
	if _, exists := fn["cache_control"]; exists {
		t.Fatal("cache_control must be stripped from map tool.function")
	}
	if fn["strict"] != true {
		t.Fatal("strict must be preserved on map tool.function")
	}
	if _, exists := origTool["cache_control"]; !exists {
		t.Fatal("caller's original tool map was mutated")
	}
}

func TestClassify422FastAPIDetail(t *testing.T) {
	body := []byte(`{"detail":[{"type":"extra_forbidden","loc":["body","messages",2,"reasoning_content"],"msg":"Extra inputs are not permitted"}]}`)
	v := Classify(422, body, time.Now())
	if v.Class != ClassRejected {
		t.Fatalf("class = %v, want ClassRejected", v.Class)
	}
	if !strings.Contains(v.Message, "body.messages.2.reasoning_content") {
		t.Fatalf("message = %q, want field path body.messages.2.reasoning_content", v.Message)
	}

	// union_tag_invalid / literal_error on 422 also classify as ClassRejected.
	unionBody := []byte(`{"detail":[{"type":"union_tag_invalid","loc":["body","messages",0],"msg":"Input tag 'developer' found using 'role' does not match any of the expected tags"}]}`)
	v2 := Classify(422, unionBody, time.Now())
	if v2.Class != ClassRejected {
		t.Fatalf("union_tag_invalid class = %v, want ClassRejected", v2.Class)
	}
}
