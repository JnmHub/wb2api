package mistral

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"wb2api/internal/jsonx"
)

func TestNormalizeBodyWhitelistSanitizesIDEFieldsAndPreservesSafeFields(t *testing.T) {
	raw := `{
		"model": "deepseek-v4-1-flash-1017",
		"stream": true,
		"stream_options": {"include_usage": true},
		"prompt_cache_key": "cache-key-abc",
		"metadata": {"call_type": "main_call", "call_source": "vibe_code"},
		"logprobs": true,
		"top_logprobs": 2,
		"chat_template_kwargs": {"enable_thinking": true},
		"x_unknown_ide_top": "drop-me",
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
				"cache_control": {"type": "ephemeral"},
				"startsNewUserRequest": true
			},
			{
				"role": "user",
				"content": "hello",
				"startsNewUserRequest": true,
				"agent": "trae-coder",
				"conversationRequestId": "req-99",
				"skipRun": false,
				"compactType": "auto",
				"isCompactInternal": true
			},
			{
				"role": "assistant",
				"content": "calling tool",
				"prefix": false,
				"cot_id": "cot-1",
				"cot_summary": "thinking summary",
				"reasoning_content": "chain of thought",
				"reasoning": "old thought",
				"reasoning_details": [{"type": "thinking"}],
				"refusal": null,
				"annotations": [],
				"parsed": {"k": "v"},
				"tool_calls": [
					{
						"id": "call_1",
						"type": "function",
						"x_tc_extra": 1,
						"function": {
							"name": "set_cache",
							"arguments": "{}",
							"x_fn_extra": "drop"
						}
					}
				]
			},
			{
				"role": "tool",
				"tool_call_id": "call_1",
				"name": "set_cache",
				"content": "ok",
				"isCompactInternal": true,
				"cache_control": {"type": "ephemeral"}
			},
			{
				"role": "user",
				"content": [
					{
						"type": "text",
						"text": "check this",
						"cache_control": {"type": "ephemeral"},
						"x_block_extra": "drop"
					},
					{
						"type": "image_url",
						"image_url": {"url": "https://example.com/a.png", "detail": "low", "x_img_extra": true},
						"cache_control": {"type": "ephemeral"}
					},
					{
						"type": "thinking",
						"thinking": [
							{"type": "text", "text": "step", "cache_control": {"type": "ephemeral"}, "x_inner": 1}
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
				"x_tool_extra": true,
				"function": {
					"name": "set_cache",
					"description": "Set cache config",
					"strict": true,
					"cache_control": {"type": "ephemeral"},
					"x_tool_fn_extra": "drop",
					"parameters": {
						"type": "object",
						"properties": {
							"cache_control": {"type": "string"},
							"strict": {"type": "boolean"}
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

	// Every non-whitelisted top-level key (including arbitrary IDE keys) must be stripped.
	for _, k := range []string{
		"chat_template_kwargs", "x_unknown_ide_top", "logprobs", "top_logprobs",
		"user", "store", "logit_bias", "include_reasoning", "usage", "mistral_scope",
		"prompt_cache_retention", "modalities", "audio", "prediction",
		"web_search_options", "verbosity", "include", "truncation",
		"thinking", "reasoning", "enable_thinking",
	} {
		if out.Has(k) {
			t.Fatalf("non-whitelisted top-level key %q was not stripped", k)
		}
	}

	// Safe & required top-level fields MUST be preserved.
	if !out.Has("stream_options") {
		t.Fatal("stream_options must be preserved")
	}
	if got, _ := out.Str("prompt_cache_key"); got != "cache-key-abc" {
		t.Fatalf("prompt_cache_key = %q, want cache-key-abc", got)
	}
	if !HasRoutingMetadata(out) {
		t.Fatal("metadata (Vibe routing block) must be preserved")
	}

	// Messages strictly whitelisted per role.
	msgs, ok := out.Arr("messages")
	if !ok || len(msgs) != 5 {
		t.Fatalf("messages len = %d, want 5", len(msgs))
	}
	m0 := msgs[0].(*jsonx.Obj)
	if role, _ := m0.Str("role"); role != "system" {
		t.Fatalf("developer role = %q, want system", role)
	}
	if m0.Len() != 2 || !m0.Has("role") || !m0.Has("content") {
		t.Fatalf("system message keys = %v, want only [role content]", m0.Keys())
	}

	m1 := msgs[1].(*jsonx.Obj)
	if m1.Len() != 2 || !m1.Has("role") || !m1.Has("content") {
		t.Fatalf("user message keys = %v, want only [role content] (all IDE private fields stripped)", m1.Keys())
	}

	m2 := msgs[2].(*jsonx.Obj)
	for _, k := range []string{"cot_id", "cot_summary", "reasoning_content", "reasoning", "reasoning_details", "refusal", "annotations", "parsed"} {
		if m2.Has(k) {
			t.Fatalf("assistant.%s must be stripped", k)
		}
	}
	if !m2.Has("prefix") || !m2.Has("tool_calls") {
		t.Fatalf("assistant prefix/tool_calls must be preserved, keys=%v", m2.Keys())
	}
	tcs, _ := m2.Arr("tool_calls")
	tc0 := tcs[0].(*jsonx.Obj)
	if tc0.Has("x_tc_extra") {
		t.Fatal("tool_calls[0].x_tc_extra must be stripped")
	}
	tcFn, _ := tc0.Obj("function")
	if tcFn.Has("x_fn_extra") || !tcFn.Has("name") || !tcFn.Has("arguments") {
		t.Fatalf("tool_calls[0].function keys = %v, want [name arguments]", tcFn.Keys())
	}

	m3 := msgs[3].(*jsonx.Obj)
	if m3.Len() != 4 || !m3.Has("tool_call_id") || !m3.Has("name") {
		t.Fatalf("tool message keys = %v, want [role tool_call_id name content]", m3.Keys())
	}

	m4 := msgs[4].(*jsonx.Obj)
	parts, _ := m4.Arr("content")
	p0 := parts[0].(*jsonx.Obj)
	if p0.Has("cache_control") || p0.Has("x_block_extra") {
		t.Fatalf("text block keys = %v, want only [type text]", p0.Keys())
	}
	p1 := parts[1].(*jsonx.Obj)
	if p1.Has("cache_control") {
		t.Fatal("image_url block cache_control must be stripped")
	}
	iu, _ := p1.Obj("image_url")
	if iu.Has("x_img_extra") || !iu.Has("url") || !iu.Has("detail") {
		t.Fatalf("image_url object keys = %v, want [url detail]", iu.Keys())
	}
	p2 := parts[2].(*jsonx.Obj)
	if p2.Has("cache_control") {
		t.Fatal("thinking block cache_control must be stripped")
	}
	nestedThinking, _ := p2.Arr("thinking")
	nt0 := nestedThinking[0].(*jsonx.Obj)
	if nt0.Has("cache_control") || nt0.Has("x_inner") {
		t.Fatalf("nested thinking block keys = %v, want [type text]", nt0.Keys())
	}

	// Tools: cache_control, strict, and extra fields stripped; parameters schema untouched.
	tools, ok := out.Arr("tools")
	if !ok || len(tools) != 1 {
		t.Fatalf("tools len = %d, want 1", len(tools))
	}
	t0 := tools[0].(*jsonx.Obj)
	if t0.Has("cache_control") || t0.Has("x_tool_extra") {
		t.Fatalf("tools[0] keys = %v, want [type function]", t0.Keys())
	}
	fn, _ := t0.Obj("function")
	if fn.Has("cache_control") || fn.Has("strict") || fn.Has("x_tool_fn_extra") {
		t.Fatalf("tools[0].function keys = %v, want [name description parameters]", fn.Keys())
	}
	params, _ := fn.Obj("parameters")
	props, _ := params.Obj("properties")
	if !props.Has("cache_control") || !props.Has("strict") {
		t.Fatal("tools[0].function.parameters (user JSON schema) must NOT be touched")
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
	origMsg := map[string]any{
		"role":                 "developer",
		"reasoning_content":    "secret",
		"startsNewUserRequest": true,
		"content": []any{
			map[string]any{"type": "text", "text": "hi", "cache_control": map[string]any{"type": "ephemeral"}, "x_extra": 1},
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

	if out.Has("reasoning") {
		t.Fatal("reasoning object must be deleted")
	}
	if got, _ := out.Str("reasoning_effort"); got != "low" {
		t.Fatalf("reasoning_effort = %q, want low (clamped from medium)", got)
	}
	if out.Has("max_completion_tokens") || out.Get("max_tokens") != 512 {
		t.Fatalf("max_completion_tokens -> max_tokens failed: %#v", out.Get("max_tokens"))
	}
	if out.Has("seed") || out.Get("random_seed") != 99 {
		t.Fatalf("random_seed = %#v, seed present = %v", out.Get("random_seed"), out.Has("seed"))
	}

	msgs, _ := out.Arr("messages")
	m0 := msgs[0].(map[string]any)
	if m0["role"] != "system" {
		t.Fatalf("role = %#v, want system", m0["role"])
	}
	if _, exists := m0["reasoning_content"]; exists {
		t.Fatal("reasoning_content must be stripped from map message")
	}
	if _, exists := m0["startsNewUserRequest"]; exists {
		t.Fatal("startsNewUserRequest must be stripped from map message")
	}
	if origMsg["role"] != "developer" || origMsg["reasoning_content"] != "secret" || origMsg["startsNewUserRequest"] != true {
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
	if _, exists := cleanPart["x_extra"]; exists {
		t.Fatal("x_extra must be stripped from map content part")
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
	if _, exists := fn["strict"]; exists {
		t.Fatal("strict must be stripped from map tool.function")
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

	unionBody := []byte(`{"detail":[{"type":"union_tag_invalid","loc":["body","messages",0],"msg":"Input tag 'developer' found using 'role' does not match any of the expected tags"}]}`)
	v2 := Classify(422, unionBody, time.Now())
	if v2.Class != ClassRejected {
		t.Fatalf("union_tag_invalid class = %v, want ClassRejected", v2.Class)
	}
}

func TestSanitizeFlatResponsesToolsAndDropsWebSearch(t *testing.T) {
	payload, err := jsonx.UnmarshalObj([]byte(`{
		"model": "deepseek-v4-1-flash-1017",
		"messages": [{"role": "user", "content": "hi"}],
		"tools": [
			{
				"type": "function",
				"name": "exec_command",
				"description": "Runs a command.",
				"strict": false,
				"parameters": {"type": "object", "properties": {"cmd": {"type": "string"}}}
			},
			{
				"type": "web_search",
				"external_web_access": true
			}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	out := payload.Clone()
	sanitizeRequest(out)
	tools, ok := out.Arr("tools")
	if !ok || len(tools) != 1 {
		t.Fatalf("tools len = %d (ok=%v), want 1 (flat function wrapped, web_search dropped)", len(tools), ok)
	}
	t0 := tools[0].(*jsonx.Obj)
	if t0.Get("type") != "function" {
		t.Fatalf("tools[0].type = %v, want function", t0.Get("type"))
	}
	fn, ok := t0.Obj("function")
	if !ok {
		t.Fatalf("tools[0].function missing: %v", t0)
	}
	if fn.Get("name") != "exec_command" || fn.Get("description") != "Runs a command." {
		t.Fatalf("tools[0].function = %v", fn)
	}
	if fn.Has("strict") {
		t.Fatal("strict must not leak into mistral function tool")
	}
}

func TestSanitizeMistral422CompatFixes(t *testing.T) {
	// 1. Temperature > 1.5 clamped to 1.5; < 0 clamped to 0.
	pHigh, err := jsonx.UnmarshalObj([]byte(`{"model":"deepseek-v4-1-flash-1017","temperature":2.0,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	outHigh := pHigh.Clone()
	sanitizeRequest(outHigh)
	if got := outHigh.Get("temperature"); got != 1.5 {
		t.Fatalf("temperature > 1.5 = %#v, want 1.5", got)
	}

	pLow, _ := jsonx.UnmarshalObj([]byte(`{"model":"deepseek-v4-1-flash-1017","temperature":-0.3,"messages":[{"role":"user","content":"hi"}]}`))
	outLow := pLow.Clone()
	sanitizeRequest(outLow)
	if got := outLow.Get("temperature"); got != 0.0 {
		t.Fatalf("temperature < 0 = %#v, want 0.0", got)
	}

	// 2. messages[] content normalization: null, missing, object, number, bool.
	pMsgs, err := jsonx.UnmarshalObj([]byte(`{
		"model": "deepseek-v4-1-flash-1017",
		"messages": [
			{"role": "tool", "tool_call_id": "c1", "content": null},
			{"role": "tool", "tool_call_id": "c2"},
			{"role": "tool", "tool_call_id": "c3", "content": {"ok": true, "n": 42}},
			{"role": "tool", "tool_call_id": "c4", "content": 123},
			{"role": "tool", "tool_call_id": "c5", "content": false},
			{"role": "assistant", "content": null, "tool_calls": [{"id": "c1", "type": "function", "function": {"name": "f", "arguments": "{}"}}]}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	outMsgs := pMsgs.Clone()
	sanitizeRequest(outMsgs)
	msgs, _ := outMsgs.Arr("messages")
	wantContents := []string{"", "", `{"ok":true,"n":42}`, "123", "false", ""}
	for i, want := range wantContents {
		m := msgs[i].(*jsonx.Obj)
		got, ok := m.Str("content")
		if !ok || got != want {
			t.Fatalf("messages[%d].content = %#v (ok=%v), want %q", i, m.Get("content"), ok, want)
		}
	}

	// 3. response_format.json_schema whitelist: keep name/description/schema/strict, strip stray "type" & extras.
	pRF, err := jsonx.UnmarshalObj([]byte(`{
		"model": "deepseek-v4-1-flash-1017",
		"messages": [{"role": "user", "content": "hi"}],
		"response_format": {
			"type": "json_schema",
			"x_extra": 1,
			"json_schema": {
				"type": "object",
				"name": "answer",
				"description": "structured output",
				"schema": {"type": "object", "properties": {"a": {"type": "string"}}},
				"strict": true,
				"additional_bogus": "drop"
			}
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	outRF := pRF.Clone()
	sanitizeRequest(outRF)
	rf, _ := outRF.Obj("response_format")
	if rf.Has("x_extra") {
		t.Fatal("response_format.x_extra must be stripped")
	}
	js, _ := rf.Obj("json_schema")
	if js.Has("type") || js.Has("additional_bogus") {
		t.Fatalf("response_format.json_schema leaked disallowed keys: %v", js.Keys())
	}
	for _, k := range []string{"name", "description", "schema", "strict"} {
		if !js.Has(k) {
			t.Fatalf("response_format.json_schema lost allowed key %q", k)
		}
	}

	// 4. Non-function tools filtered and orphan tool_choice deleted when no tools survive.
	pTools, err := jsonx.UnmarshalObj([]byte(`{
		"model": "deepseek-v4-1-flash-1017",
		"messages": [{"role": "user", "content": "hi"}],
		"tools": [
			{"type": "code_interpreter"},
			{"type": "web_search", "external_web_access": true},
			{"type": "custom_weird", "function": {"name": "bad"}}
		],
		"tool_choice": "auto",
		"parallel_tool_calls": true
	}`))
	if err != nil {
		t.Fatal(err)
	}
	outTools := pTools.Clone()
	sanitizeRequest(outTools)
	if outTools.Has("tools") || outTools.Has("tool_choice") || outTools.Has("parallel_tool_calls") {
		t.Fatalf("all non-function tools dropped -> tools/tool_choice/parallel_tool_calls must be removed")
	}
}
