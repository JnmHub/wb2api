package mistral

import (
	"strings"

	"wb2api/internal/jsonx"
)

// forbiddenTopLevelKeys are OpenAI / Anthropic / gateway extension fields that
// Mistral's FastAPI schema rejects with HTTP 422 (extra_forbidden).
//
// Deliberately NOT listed (live-verified 200 OK on Mistral; stripping would
// break streaming usage reporting or prefix cache hit rates):
//   - stream_options
//   - prompt_cache_key
//   - metadata
//   - logprobs, top_logprobs
//   - tools[].function.strict
var forbiddenTopLevelKeys = []string{
	"user",
	"store",
	"logit_bias",
	"include_reasoning",
	"usage",
	"mistral_scope",
	"prompt_cache_retention",
	"modalities",
	"audio",
	"prediction",
	"web_search_options",
	"verbosity",
	"include",
	"truncation",
	"thinking",
	"reasoning",
	"enable_thinking",
}

// allowedServiceTiers is the exact set of service_tier literals Mistral accepts.
// OpenAI SDKs often send "default", which Mistral rejects with HTTP 422.
var allowedServiceTiers = map[string]string{
	"auto":          "auto",
	"priority":      "priority",
	"fast":          "fast",
	"standard_only": "standard_only",
}

// forbiddenMessageKeys are per-message fields emitted by reasoning models or
// Anthropic/OpenAI clients that Mistral rejects with HTTP 422 extra_forbidden.
var forbiddenMessageKeys = []string{
	"reasoning_content",
	"reasoning",
	"reasoning_details",
	"cache_control",
	"refusal",
	"annotations",
	"parsed",
}

// sanitizeRequest strips fields Mistral's strict Pydantic/FastAPI schema
// rejects while preserving caller inputs without mutating the original payload
// (jsonx.Obj.Clone is shallow, so nested slices and objects are copied on write).
func sanitizeRequest(out *jsonx.Obj) {
	if out == nil {
		return
	}
	for _, k := range forbiddenTopLevelKeys {
		out.Delete(k)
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
	if messages, ok := out.Arr("messages"); ok {
		if cleaned, changed := sanitizeMessages(messages); changed {
			out.Set("messages", cleaned)
		}
	}
	if tools, ok := out.Arr("tools"); ok {
		if cleaned, changed := sanitizeTools(tools); changed {
			out.Set("tools", cleaned)
		}
	}
}

// sanitizeMessages normalizes role "developer" -> "system", removes forbidden
// message-level fields, and strips cache_control inside content/thinking arrays.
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
		var cloned *jsonx.Obj
		ensure := func() *jsonx.Obj {
			if cloned == nil {
				cloned = m.Clone()
			}
			return cloned
		}
		if role, ok := m.Str("role"); ok && strings.EqualFold(role, "developer") {
			ensure().Set("role", "system")
		}
		for _, k := range forbiddenMessageKeys {
			if m.Has(k) {
				ensure().Delete(k)
			}
		}
		if parts, ok := m.Arr("content"); ok {
			if cleaned, changed := sanitizeContentParts(parts); changed {
				ensure().Set("content", cleaned)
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
		var cloned map[string]any
		ensure := func() map[string]any {
			if cloned == nil {
				cloned = cloneMap(m)
			}
			return cloned
		}
		if role, ok := m["role"].(string); ok && strings.EqualFold(role, "developer") {
			ensure()["role"] = "system"
		}
		for _, k := range forbiddenMessageKeys {
			if _, exists := m[k]; exists {
				delete(ensure(), k)
			}
		}
		if parts, ok := m["content"].([]any); ok {
			if cleaned, changed := sanitizeContentParts(parts); changed {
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

// sanitizeContentParts strips cache_control from each content block and any
// nested thinking/content arrays inside blocks.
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
		var cloned *jsonx.Obj
		ensure := func() *jsonx.Obj {
			if cloned == nil {
				cloned = p.Clone()
			}
			return cloned
		}
		if p.Has("cache_control") {
			ensure().Delete("cache_control")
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
		var cloned map[string]any
		ensure := func() map[string]any {
			if cloned == nil {
				cloned = cloneMap(p)
			}
			return cloned
		}
		if _, exists := p["cache_control"]; exists {
			delete(ensure(), "cache_control")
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

// sanitizeTools strips cache_control from each tool object and from the
// top-level of tool.function. It deliberately leaves tool.function.strict and
// tool.function.parameters untouched (parameters is user-owned JSON schema).
func sanitizeTools(tools []any) ([]any, bool) {
	var out []any
	for i, raw := range tools {
		cleaned, changed := sanitizeTool(raw)
		if !changed {
			continue
		}
		if out == nil {
			out = make([]any, len(tools))
			copy(out, tools)
		}
		out[i] = cleaned
	}
	if out == nil {
		return tools, false
	}
	return out, true
}

func sanitizeTool(raw any) (any, bool) {
	switch t := raw.(type) {
	case *jsonx.Obj:
		if t == nil {
			return raw, false
		}
		var cloned *jsonx.Obj
		ensure := func() *jsonx.Obj {
			if cloned == nil {
				cloned = t.Clone()
			}
			return cloned
		}
		if t.Has("cache_control") {
			ensure().Delete("cache_control")
		}
		if fn, ok := t.Lookup("function"); ok {
			if cleanedFn, changed := stripKey(fn, "cache_control"); changed {
				ensure().Set("function", cleanedFn)
			}
		}
		if cloned == nil {
			return raw, false
		}
		return cloned, true

	case map[string]any:
		if t == nil {
			return raw, false
		}
		var cloned map[string]any
		ensure := func() map[string]any {
			if cloned == nil {
				cloned = cloneMap(t)
			}
			return cloned
		}
		if _, exists := t["cache_control"]; exists {
			delete(ensure(), "cache_control")
		}
		if fn, exists := t["function"]; exists {
			if cleanedFn, changed := stripKey(fn, "cache_control"); changed {
				ensure()["function"] = cleanedFn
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

func stripKey(raw any, key string) (any, bool) {
	switch obj := raw.(type) {
	case *jsonx.Obj:
		if obj == nil || !obj.Has(key) {
			return raw, false
		}
		c := obj.Clone()
		c.Delete(key)
		return c, true
	case map[string]any:
		if obj == nil {
			return raw, false
		}
		if _, exists := obj[key]; !exists {
			return raw, false
		}
		c := cloneMap(obj)
		delete(c, key)
		return c, true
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
