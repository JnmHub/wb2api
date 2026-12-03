package mistral

import (
	"encoding/json"
	"math"
	"strings"

	"wb2api/internal/jsonx"
)

// allowedTopLevelKeys is the strict whitelist of top-level fields Mistral's
// /v1/chat/completions Pydantic schema accepts (extra="forbid").
//
// Any client/IDE extension field outside this set (chat_template_kwargs, store,
// user, logit_bias, include_reasoning, usage, logprobs, top_logprobs,
// modalities, audio, prediction, web_search_options, verbosity, mistral_scope,
// prompt_cache_retention, thinking, reasoning, enable_thinking, or arbitrary
// private IDE keys) is stripped automatically.
//
// Deliberately INCLUDED:
//   - stream_options: live-verified 200 OK; required for streaming usage totals.
//   - prompt_cache_key: live-verified 200 OK; preserves prefix cache hits.
//   - metadata: live-verified 200 OK; carries Vibe $300 billing routing keys.
var allowedTopLevelKeys = map[string]bool{
	"model":               true,
	"messages":            true,
	"temperature":         true,
	"top_p":               true,
	"max_tokens":          true,
	"min_tokens":          true,
	"stream":              true,
	"stream_options":      true,
	"stop":                true,
	"random_seed":         true,
	"response_format":     true,
	"tools":               true,
	"tool_choice":         true,
	"parallel_tool_calls": true,
	"presence_penalty":    true,
	"frequency_penalty":   true,
	"n":                   true,
	"safe_prompt":         true,
	"prompt_cache_key":    true,
	"reasoning_effort":    true,
	"metadata":            true,
	"service_tier":        true,
}

// allowedServiceTiers is the exact set of service_tier literals Mistral accepts.
// OpenAI SDKs often send "default", which Mistral rejects with HTTP 422.
var allowedServiceTiers = map[string]string{
	"auto":          "auto",
	"priority":      "priority",
	"fast":          "fast",
	"standard_only": "standard_only",
}

// Per-role message field whitelists matching Mistral's ChatMessage union schema.
var (
	allowedSystemMsgKeys = map[string]bool{
		"role":    true,
		"content": true,
	}
	allowedUserMsgKeys = map[string]bool{
		"role":    true,
		"content": true,
	}
	allowedAssistantMsgKeys = map[string]bool{
		"role":       true,
		"content":    true,
		"tool_calls": true,
		"prefix":     true,
	}
	allowedToolMsgKeys = map[string]bool{
		"role":         true,
		"content":      true,
		"tool_call_id": true,
		"name":         true,
	}
)

// Content-block whitelists keyed by block "type".
var allowedContentBlockKeys = map[string]map[string]bool{
	"text":         {"type": true, "text": true},
	"image_url":    {"type": true, "image_url": true},
	"document_url": {"type": true, "document_url": true, "document_name": true},
	"input_audio":  {"type": true, "input_audio": true},
	"thinking":     {"type": true, "thinking": true, "signature": true, "closed": true},
	"reference":    {"type": true, "reference_ids": true},
	"tool_result":  {"type": true, "tool_use_id": true, "content": true, "is_error": true},
}

var (
	allowedImageURLObjKeys = map[string]bool{
		"url":    true,
		"detail": true,
	}
	allowedToolCallKeys = map[string]bool{
		"id":       true,
		"type":     true,
		"function": true,
		"index":    true,
	}
	allowedToolCallFunctionKeys = map[string]bool{
		"name":      true,
		"arguments": true,
	}
	allowedToolDefKeys = map[string]bool{
		"type":     true,
		"function": true,
	}
	allowedToolDefFunctionKeys = map[string]bool{
		"name":        true,
		"description": true,
		"parameters":  true,
	}
	allowedResponseFormatKeys = map[string]bool{
		"type":        true,
		"json_schema": true,
	}
	allowedJSONSchemaKeys = map[string]bool{
		"name":        true,
		"description": true,
		"schema":      true,
		"strict":      true,
	}
)

const mistralMaxTemperature = 1.5

// sanitizeRequest applies strict Mistral whitelists to top-level keys,
// messages[] (per role), content blocks, tool_calls[], and tools[] on a copy
// without mutating the caller's original payload (jsonx.Obj.Clone is shallow,
// so nested slices and objects are copied on write).
func sanitizeRequest(out *jsonx.Obj) {
	if out == nil {
		return
	}
	for _, k := range out.Keys() {
		if !allowedTopLevelKeys[k] {
			out.Delete(k)
		}
	}
	if out.Has("service_tier") {
		if tier, ok := out.Str("service_tier"); ok {
			if canonical, ok := allowedServiceTiers[strings.ToLower(strings.TrimSpace(tier))]; ok {
				out.Set("service_tier", canonical)
			} else {
				out.Delete("service_tier")
			}
		} else {
			out.Delete("service_tier")
		}
	}
	if out.Has("temperature") {
		sanitizeTemperature(out)
	}
	if out.Has("response_format") {
		sanitizeResponseFormat(out)
	}
	if messages, ok := out.Arr("messages"); ok {
		if cleaned, changed := sanitizeMessages(messages); changed {
			out.Set("messages", cleaned)
		}
	}
	if tools, ok := out.Arr("tools"); ok {
		if cleaned, changed := sanitizeTools(tools); changed {
			if len(cleaned) == 0 {
				out.Delete("tools")
				out.Delete("tool_choice")
				out.Delete("parallel_tool_calls")
			} else {
				out.Set("tools", cleaned)
			}
		}
	}
}

// sanitizeTemperature clamps temperature to Mistral's [0, 1.5] range so
// OpenAI clients sending temperature=1.8 or 2.0 do not trigger HTTP 422.
func sanitizeTemperature(out *jsonx.Obj) {
	raw, ok := out.Lookup("temperature")
	if !ok {
		return
	}
	if raw == nil {
		out.Delete("temperature")
		return
	}
	v, ok := toFloat64(raw)
	if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
		out.Delete("temperature")
		return
	}
	if v > mistralMaxTemperature {
		out.Set("temperature", mistralMaxTemperature)
	} else if v < 0 {
		out.Set("temperature", 0.0)
	}
}

func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint64:
		return float64(n), true
	default:
		return 0, false
	}
}

// sanitizeResponseFormat whitelists response_format keys and strips disallowed
// extra fields (such as a stray "type") from response_format.json_schema so
// Mistral does not reject it with extra_forbidden 422.
func sanitizeResponseFormat(out *jsonx.Obj) {
	rf, ok := out.Lookup("response_format")
	if !ok || rf == nil {
		return
	}
	cleaned, changed := filterObjectKeys(rf, allowedResponseFormatKeys)
	if js, ok := objLookup(cleaned, "json_schema"); ok && js != nil {
		if cleanedJS, jsChanged := filterObjectKeys(js, allowedJSONSchemaKeys); jsChanged {
			cleaned = setObjFieldCopy(cleaned, "json_schema", cleanedJS)
			changed = true
		}
	}
	if changed {
		out.Set("response_format", cleaned)
	}
}

// normalizeMessageContent ensures message.content satisfies Mistral's schema:
//   - nil/missing content on tool/user/system (or explicit null on any role)
//     becomes "".
//   - string passes through untouched; []any runs sanitizeContentParts.
//   - any other JSON type (object/number/bool) is JSON-marshaled to string.
func normalizeMessageContent(val any, hasContent bool, role string, hasToolCalls bool) (any, bool) {
	r := strings.ToLower(strings.TrimSpace(role))
	if !hasContent || val == nil {
		if hasContent && val == nil {
			return "", true
		}
		if r == "tool" || r == "user" || r == "system" || (r == "assistant" && !hasToolCalls) {
			return "", true
		}
		return val, false
	}
	switch c := val.(type) {
	case string:
		return c, false
	case []any:
		return sanitizeContentParts(c)
	default:
		if b, err := jsonx.Marshal(c); err == nil {
			return string(b), true
		}
		if b, err := json.Marshal(c); err == nil {
			return string(b), true
		}
		return "", true
	}
}

func allowedKeysForRole(role string) map[string]bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "system":
		return allowedSystemMsgKeys
	case "user":
		return allowedUserMsgKeys
	case "assistant":
		return allowedAssistantMsgKeys
	case "tool":
		return allowedToolMsgKeys
	default:
		return allowedUserMsgKeys
	}
}

// sanitizeMessages normalizes role "developer" -> "system", strips every
// non-whitelisted per-role message field (including all IDE/agent private
// fields), and sanitizes nested content[] and tool_calls[] arrays.
func sanitizeMessages(messages []any) ([]any, bool) {
	var out []any
	for i, raw := range messages {
		cleaned, changed := sanitizeMessage(raw)
		if !changed {
			continue
		}
		if out == nil {
			out = make([]any, len(messages))
			copy(out, messages)
		}
		out[i] = cleaned
	}
	if out == nil {
		return messages, false
	}
	return out, true
}

func sanitizeMessage(raw any) (any, bool) {
	switch m := raw.(type) {
	case *jsonx.Obj:
		if m == nil {
			return raw, false
		}
		role, _ := m.Str("role")
		normRole := role
		roleChanged := false
		if strings.EqualFold(strings.TrimSpace(role), "developer") {
			normRole = "system"
			roleChanged = true
		}
		allowed := allowedKeysForRole(normRole)

		var cloned *jsonx.Obj
		ensure := func() *jsonx.Obj {
			if cloned == nil {
				cloned = m.Clone()
			}
			return cloned
		}
		if roleChanged {
			ensure().Set("role", normRole)
		}
		for _, k := range m.Keys() {
			if !allowed[k] {
				ensure().Delete(k)
			}
		}
		contentVal, hasContent := m.Lookup("content")
		_, hasCalls := m.Lookup("tool_calls")
		if cleanedContent, changed := normalizeMessageContent(contentVal, hasContent, normRole, hasCalls); changed {
			ensure().Set("content", cleanedContent)
		}
		if allowed["tool_calls"] {
			if calls, ok := m.Arr("tool_calls"); ok {
				if cleaned, changed := sanitizeToolCalls(calls); changed {
					ensure().Set("tool_calls", cleaned)
				}
			}
		}
		if cloned == nil {
			return raw, false
		}
		return cloned, true

	case map[string]any:
		if m == nil {
			return raw, false
		}
		role, _ := m["role"].(string)
		normRole := role
		roleChanged := false
		if strings.EqualFold(strings.TrimSpace(role), "developer") {
			normRole = "system"
			roleChanged = true
		}
		allowed := allowedKeysForRole(normRole)

		var cloned map[string]any
		ensure := func() map[string]any {
			if cloned == nil {
				cloned = cloneMap(m)
			}
			return cloned
		}
		if roleChanged {
			ensure()["role"] = normRole
		}
		for k := range m {
			if !allowed[k] {
				delete(ensure(), k)
			}
		}
		contentVal, hasContent := m["content"]
		_, hasCalls := m["tool_calls"]
		if cleanedContent, changed := normalizeMessageContent(contentVal, hasContent, normRole, hasCalls); changed {
			ensure()["content"] = cleanedContent
		}
		if allowed["tool_calls"] {
			if calls, ok := m["tool_calls"].([]any); ok {
				if cleaned, changed := sanitizeToolCalls(calls); changed {
					ensure()["tool_calls"] = cleaned
				}
			}
		}
		if cloned == nil {
			return raw, false
		}
		return cloned, true

	default:
		return raw, false
	}
}

// sanitizeContentParts cleans every content block and any nested thinking[] /
// content[] arrays.
func sanitizeContentParts(parts []any) ([]any, bool) {
	var out []any
	for i, raw := range parts {
		cleaned, changed := sanitizeContentPart(raw)
		if !changed {
			continue
		}
		if out == nil {
			out = make([]any, len(parts))
			copy(out, parts)
		}
		out[i] = cleaned
	}
	if out == nil {
		return parts, false
	}
	return out, true
}

func sanitizeContentPart(raw any) (any, bool) {
	switch p := raw.(type) {
	case *jsonx.Obj:
		if p == nil {
			return raw, false
		}
		typ, _ := p.Str("type")
		allowed := allowedContentBlockKeys[strings.ToLower(strings.TrimSpace(typ))]
		var cloned *jsonx.Obj
		ensure := func() *jsonx.Obj {
			if cloned == nil {
				cloned = p.Clone()
			}
			return cloned
		}
		if allowed != nil {
			for _, k := range p.Keys() {
				if !allowed[k] {
					ensure().Delete(k)
				}
			}
		} else if p.Has("cache_control") {
			ensure().Delete("cache_control")
		}
		if iu, ok := p.Lookup("image_url"); ok {
			if cleaned, changed := filterObjectKeys(iu, allowedImageURLObjKeys); changed {
				ensure().Set("image_url", cleaned)
			}
		}
		if nested, ok := p.Arr("thinking"); ok {
			if cleaned, changed := sanitizeContentParts(nested); changed {
				ensure().Set("thinking", cleaned)
			}
		}
		if nested, ok := p.Arr("content"); ok {
			if cleaned, changed := sanitizeContentParts(nested); changed {
				ensure().Set("content", cleaned)
			}
		}
		if cloned == nil {
			return raw, false
		}
		return cloned, true

	case map[string]any:
		if p == nil {
			return raw, false
		}
		typ, _ := p["type"].(string)
		allowed := allowedContentBlockKeys[strings.ToLower(strings.TrimSpace(typ))]
		var cloned map[string]any
		ensure := func() map[string]any {
			if cloned == nil {
				cloned = cloneMap(p)
			}
			return cloned
		}
		if allowed != nil {
			for k := range p {
				if !allowed[k] {
					delete(ensure(), k)
				}
			}
		} else if _, exists := p["cache_control"]; exists {
			delete(ensure(), "cache_control")
		}
		if iu, exists := p["image_url"]; exists {
			if cleaned, changed := filterObjectKeys(iu, allowedImageURLObjKeys); changed {
				ensure()["image_url"] = cleaned
			}
		}
		if nested, ok := p["thinking"].([]any); ok {
			if cleaned, changed := sanitizeContentParts(nested); changed {
				ensure()["thinking"] = cleaned
			}
		}
		if nested, ok := p["content"].([]any); ok {
			if cleaned, changed := sanitizeContentParts(nested); changed {
				ensure()["content"] = cleaned
			}
		}
		if cloned == nil {
			return raw, false
		}
		return cloned, true

	default:
		return raw, false
	}
}

func sanitizeToolCalls(calls []any) ([]any, bool) {
	var out []any
	for i, raw := range calls {
		cleaned, changed := sanitizeToolCall(raw)
		if !changed {
			continue
		}
		if out == nil {
			out = make([]any, len(calls))
			copy(out, calls)
		}
		out[i] = cleaned
	}
	if out == nil {
		return calls, false
	}
	return out, true
}

func sanitizeToolCall(raw any) (any, bool) {
	cleaned, changed := filterObjectKeys(raw, allowedToolCallKeys)
	if fn, ok := objLookup(cleaned, "function"); ok {
		if cleanedFn, fnChanged := filterObjectKeys(fn, allowedToolCallFunctionKeys); fnChanged {
			cleaned = setObjFieldCopy(cleaned, "function", cleanedFn)
			changed = true
		}
	}
	return cleaned, changed
}

// sanitizeTools whitelists each tool object to {type, function} and
// tool.function to {name, description, parameters}, stripping cache_control,
// strict, and any unknown extension keys while leaving tool.function.parameters
// (user-owned JSON schema) completely untouched.
func sanitizeTools(tools []any) ([]any, bool) {
	var out []any
	for i, raw := range tools {
		cleaned, changed, keep := sanitizeTool(raw)
		if !keep {
			if out == nil {
				out = make([]any, 0, len(tools))
				out = append(out, tools[:i]...)
			}
			continue
		}
		if !changed {
			if out != nil {
				out = append(out, raw)
			}
			continue
		}
		if out == nil {
			out = make([]any, 0, len(tools))
			out = append(out, tools[:i]...)
		}
		out = append(out, cleaned)
	}
	if out == nil {
		return tools, false
	}
	return out, true
}

func sanitizeTool(raw any) (any, bool, bool) {
	// Responses API clients (such as Codex CLI) pass flat function tools
	// {type:"function", name, description, parameters} rather than Chat's
	// nested {type:"function", function:{...}}, and may also pass built-in
	// non-function tools like {type:"web_search"}, {type:"code_interpreter"},
	// or {type:"file_search"} which Mistral rejects with literal_error 422.
	wrapped, wasFlat := wrapFlatFunctionTool(raw)
	if _, hasFn := objLookup(wrapped, "function"); !hasFn {
		return nil, true, false
	}
	// Reject non-"function" tool types (avoid literal_error 422); normalize
	// missing/mixed-case type to "function".
	if tRaw, hasType := objLookup(wrapped, "type"); hasType {
		tStr, isStr := tRaw.(string)
		if !isStr || (tStr != "" && !strings.EqualFold(tStr, "function")) {
			return nil, true, false
		}
	}
	cleaned, changed := filterObjectKeys(wrapped, allowedToolDefKeys)
	if tRaw, _ := objLookup(cleaned, "type"); tRaw != "function" {
		cleaned = setObjFieldCopy(cleaned, "type", "function")
		changed = true
	}
	if fn, ok := objLookup(cleaned, "function"); ok {
		if cleanedFn, fnChanged := filterObjectKeys(fn, allowedToolDefFunctionKeys); fnChanged {
			cleaned = setObjFieldCopy(cleaned, "function", cleanedFn)
			changed = true
		}
	}
	return cleaned, changed || wasFlat, true
}

func wrapFlatFunctionTool(raw any) (any, bool) {
	if _, hasFn := objLookup(raw, "function"); hasFn {
		return raw, false
	}
	nameRaw, hasName := objLookup(raw, "name")
	name, _ := nameRaw.(string)
	if !hasName || strings.TrimSpace(name) == "" {
		return raw, false
	}
	if tRaw, hasType := objLookup(raw, "type"); hasType {
		if tStr, ok := tRaw.(string); ok && tStr != "" && !strings.EqualFold(tStr, "function") {
			return raw, false
		}
	}
	fn := jsonx.NewObj()
	fn.Set("name", name)
	if desc, ok := objLookup(raw, "description"); ok && desc != nil {
		fn.Set("description", desc)
	}
	if params, ok := objLookup(raw, "parameters"); ok && params != nil {
		fn.Set("parameters", params)
	} else if schema, ok := objLookup(raw, "input_schema"); ok && schema != nil {
		fn.Set("parameters", schema)
	} else {
		p := jsonx.NewObj()
		p.Set("type", "object")
		p.Set("properties", jsonx.NewObj())
		fn.Set("parameters", p)
	}
	out := jsonx.NewObj()
	out.Set("type", "function")
	out.Set("function", fn)
	return out, true
}

func filterObjectKeys(raw any, allowed map[string]bool) (any, bool) {
	switch obj := raw.(type) {
	case *jsonx.Obj:
		if obj == nil {
			return raw, false
		}
		var cloned *jsonx.Obj
		for _, k := range obj.Keys() {
			if !allowed[k] {
				if cloned == nil {
					cloned = obj.Clone()
				}
				cloned.Delete(k)
			}
		}
		if cloned == nil {
			return raw, false
		}
		return cloned, true

	case map[string]any:
		if obj == nil {
			return raw, false
		}
		var cloned map[string]any
		for k := range obj {
			if !allowed[k] {
				if cloned == nil {
					cloned = cloneMap(obj)
				}
				delete(cloned, k)
			}
		}
		if cloned == nil {
			return raw, false
		}
		return cloned, true

	default:
		return raw, false
	}
}

func lookupNestedStr(out *jsonx.Obj, objKey, fieldKey string) (string, bool) {
	if out == nil {
		return "", false
	}
	v, ok := out.Lookup(objKey)
	if !ok || v == nil {
		return "", false
	}
	switch obj := v.(type) {
	case *jsonx.Obj:
		if obj == nil {
			return "", false
		}
		return obj.Str(fieldKey)
	case map[string]any:
		s, ok := obj[fieldKey].(string)
		return s, ok
	default:
		return "", false
	}
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
