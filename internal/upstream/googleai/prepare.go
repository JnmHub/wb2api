package googleai

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"wb2api/internal/jsonx"
	"wb2api/internal/upstream/chathistory"
)

// ErrEmptyBody is returned when the caller passed a nil request payload.
var ErrEmptyBody = errors.New("empty Google AI Ultra request")

var officeDocMIMEs = map[string]bool{
	"application/pdf": true,
	"text/csv":        true,
	"application/msword": true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.template": true,
	"application/vnd.oasis.opendocument.text":                                 true,
	"application/vnd.ms-powerpoint":                                           true,
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": true,
	"application/vnd.oasis.opendocument.presentation":                           true,
	"application/vnd.ms-excel":                                                  true,
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         true,
	"application/vnd.oasis.opendocument.spreadsheet":                            true,
}

// PrepareBody lowers an OpenAI Chat Completions payload into a Google
// Interactions API body matching anomalyco/opencode's google-interactions
// protocol. The caller's payload is never mutated.
func PrepareBody(payload *jsonx.Obj, model string, limits chathistory.Limits) ([]byte, int, error) {
	if payload == nil {
		return nil, 0, ErrEmptyBody
	}
	src := payload.Clone()
	removedTokens := 0
	if limits.Tokens > 0 || limits.Bytes > 0 {
		var err error
		if _, removedTokens, err = limits.Marshal(src, nil); err != nil {
			return nil, 0, err
		}
	}

	wireModel := CanonicalModel(model)
	if wireModel == "" {
		wireModel, _ = src.Str("model")
		wireModel = CanonicalModel(wireModel)
	}
	if wireModel == "" {
		return nil, 0, errors.New("model is required on google-ai-plan channel")
	}

	msgs, _ := src.Arr("messages")
	systemParts, steps, err := lowerMessages(msgs)
	if err != nil {
		return nil, 0, err
	}
	if len(steps) == 0 {
		return nil, 0, errors.New("at least one non-system message is required")
	}

	tools, err := lowerTools(src)
	if err != nil {
		return nil, 0, err
	}

	genCfg := map[string]any{
		"thinking_summaries": "auto",
	}
	if maxTok, ok := intField(src, "max_completion_tokens"); ok && maxTok > 0 {
		genCfg["max_output_tokens"] = maxTok
	} else if maxTok, ok := intField(src, "max_tokens"); ok && maxTok > 0 {
		genCfg["max_output_tokens"] = maxTok
	} else if maxTok, ok := intField(src, "max_output_tokens"); ok && maxTok > 0 {
		genCfg["max_output_tokens"] = maxTok
	}
	if temp, ok := floatField(src, "temperature"); ok {
		genCfg["temperature"] = temp
	}
	if topP, ok := floatField(src, "top_p"); ok {
		genCfg["top_p"] = topP
	}
	if seed, ok := intField(src, "seed"); ok {
		genCfg["seed"] = seed
	}
	if stops := extractStops(src.Get("stop")); len(stops) > 0 {
		genCfg["stop_sequences"] = stops
	}
	if level := mapThinkingLevel(src); level != "" {
		genCfg["thinking_level"] = level
	}
	if len(tools) > 0 {
		if choice := mapToolChoice(src.Get("tool_choice")); choice != nil {
			genCfg["tool_choice"] = choice
		}
	}

	body := map[string]any{
		"model":             wireModel,
		"input":             steps,
		"stream":            true,
		"store":             false,
		"generation_config": genCfg,
	}
	if len(systemParts) > 0 {
		body["system_instruction"] = strings.Join(systemParts, "\n")
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}

	wire, err := json.Marshal(body)
	if err != nil {
		return nil, 0, err
	}
	return wire, removedTokens, nil
}

func lowerMessages(msgs []any) ([]string, []map[string]any, error) {
	var systemParts []string
	var steps []map[string]any
	callNames := map[string]string{}
	seenNonSystem := false

	appendContent := func(stepType string, part map[string]any, startIdx int) {
		if len(steps) > startIdx {
			last := steps[len(steps)-1]
			if last["type"] == stepType {
				if arr, ok := last["content"].([]map[string]any); ok {
					last["content"] = append(arr, part)
					return
				}
			}
		}
		steps = append(steps, map[string]any{
			"type":    stepType,
			"content": []map[string]any{part},
		})
	}

	for _, raw := range msgs {
		m := asObj(raw)
		if m == nil {
			continue
		}
		role, _ := m.Str("role")
		role = strings.ToLower(strings.TrimSpace(role))

		if role == "system" || role == "developer" {
			text := flattenText(m.Get("content"))
			if text == "" {
				continue
			}
			if !seenNonSystem {
				systemParts = append(systemParts, text)
			} else {
				wrapped := "<system-update>\n" + escapeSystemUpdate(text) + "\n</system-update>"
				steps = append(steps, map[string]any{
					"type":    "user_input",
					"content": []map[string]any{{"type": "text", "text": wrapped}},
				})
			}
			continue
		}
		seenNonSystem = true

		switch role {
		case "user":
			parts, err := lowerUserParts(m.Get("content"))
			if err != nil {
				return nil, nil, err
			}
			if len(parts) > 0 {
				steps = append(steps, map[string]any{
					"type":    "user_input",
					"content": parts,
				})
			}

		case "assistant":
			startIdx := len(steps)
			if rc := firstNonEmpty(strVal(m.Get("reasoning_content")), strVal(m.Get("reasoning"))); rc != "" {
				steps = append(steps, map[string]any{
					"type":    "thought",
					"summary": []map[string]any{{"type": "text", "text": rc}},
				})
			}
			if content := m.Get("content"); content != nil {
				parts, err := lowerUserParts(content)
				if err != nil {
					return nil, nil, err
				}
				for _, p := range parts {
					appendContent("model_output", p, startIdx)
				}
			}
			if calls, ok := m.Arr("tool_calls"); ok {
				for _, rawCall := range calls {
					c := asObj(rawCall)
					if c == nil {
						continue
					}
					fn := asObj(c.Get("function"))
					if fn == nil {
						continue
					}
					id, _ := c.Str("id")
					name, _ := fn.Str("name")
					if name == "" {
						continue
					}
					if id != "" {
						callNames[id] = name
					}
					args := parseArgumentsObject(fn.Get("arguments"))
					steps = append(steps, map[string]any{
						"type":      "function_call",
						"id":        id,
						"name":      name,
						"arguments": args,
						"signature": SkipThoughtSignatureValidator,
					})
				}
			}

		case "tool", "function":
			callID, _ := m.Str("tool_call_id")
			name, _ := m.Str("name")
			if name == "" && callID != "" {
				name = callNames[callID]
			}
			if name == "" {
				name = "tool"
			}
			result := lowerToolResultValue(m.Get("content"))
			steps = append(steps, map[string]any{
				"type":    "function_result",
				"call_id": callID,
				"name":    name,
				"result":  result,
			})
		}
	}
	return systemParts, steps, nil
}

func lowerUserParts(content any) ([]map[string]any, error) {
	switch v := content.(type) {
	case nil:
		return nil, nil
	case string:
		if v == "" {
			return nil, nil
		}
		return []map[string]any{{"type": "text", "text": v}}, nil
	case []any:
		var out []map[string]any
		for _, item := range v {
			p := asObj(item)
			if p == nil {
				continue
			}
			typ, _ := p.Str("type")
			switch typ {
			case "text", "input_text", "output_text":
				if s, ok := p.Str("text"); ok && s != "" {
					out = append(out, map[string]any{"type": "text", "text": s})
				}
			case "image_url", "input_image":
				part, err := lowerImagePart(p)
				if err != nil {
					return nil, err
				}
				if part != nil {
					out = append(out, part)
				}
			case "file", "input_file":
				part, err := lowerFilePart(p)
				if err != nil {
					return nil, err
				}
				if part != nil {
					out = append(out, part)
				}
			}
		}
		return out, nil
	default:
		b, err := jsonx.Marshal(v)
		if err != nil || len(b) == 0 {
			return nil, err
		}
		return []map[string]any{{"type": "text", "text": string(b)}}, nil
	}
}

func lowerImagePart(p *jsonx.Obj) (map[string]any, error) {
	rawURL, _ := p.Str("image_url")
	if rawURL == "" {
		if nested := asObj(p.Get("image_url")); nested != nil {
			rawURL, _ = nested.Str("url")
		}
	}
	if rawURL == "" {
		rawURL, _ = p.Str("url")
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, nil
	}
	if strings.HasPrefix(rawURL, "data:") {
		head, data, ok := strings.Cut(rawURL, ",")
		if !ok || !strings.HasSuffix(head, ";base64") || data == "" {
			return nil, errors.New("Google Interactions requires base64 data URLs for inline images")
		}
		mimeType := strings.TrimSuffix(strings.TrimPrefix(head, "data:"), ";base64")
		if mimeType == "" {
			mimeType = "image/png"
		}
		return map[string]any{
			"type":      "image",
			"data":      data,
			"mime_type": mimeType,
		}, nil
	}
	return map[string]any{
		"type":      "image",
		"uri":       rawURL,
		"mime_type": guessImageMIME(rawURL),
	}, nil
}

func lowerFilePart(p *jsonx.Obj) (map[string]any, error) {
	src := p
	if nested := asObj(p.Get("file")); nested != nil {
		src = nested
	}
	data, _ := src.Str("file_data")
	head, encoded, ok := strings.Cut(strings.TrimSpace(data), ",")
	if !ok || !strings.HasPrefix(head, "data:") || !strings.HasSuffix(head, ";base64") || encoded == "" {
		return nil, errors.New("Google Interactions file input requires inline base64 data URL")
	}
	mimeType := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(head, "data:"), ";base64")))
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		return map[string]any{"type": "image", "data": encoded, "mime_type": mimeType}, nil
	case strings.HasPrefix(mimeType, "audio/"):
		return map[string]any{"type": "audio", "data": encoded, "mime_type": mimeType}, nil
	case strings.HasPrefix(mimeType, "video/"):
		return map[string]any{"type": "video", "data": encoded, "mime_type": mimeType}, nil
	case officeDocMIMEs[mimeType]:
		return map[string]any{"type": "document", "data": encoded, "mime_type": mimeType}, nil
	default:
		return nil, fmt.Errorf("Google Interactions does not support %s document input", mimeType)
	}
}

func lowerTools(src *jsonx.Obj) ([]map[string]any, error) {
	rawTools, ok := src.Arr("tools")
	if !ok || len(rawTools) == 0 {
		return nil, nil
	}
	out := make([]map[string]any, 0, len(rawTools))
	for _, item := range rawTools {
		t := asObj(item)
		if t == nil {
			continue
		}
		typ, _ := t.Str("type")
		if typ != "" && typ != "function" {
			continue
		}
		fn := t
		if nested := asObj(t.Get("function")); nested != nil {
			fn = nested
		}
		name, _ := fn.Str("name")
		if name == "" {
			continue
		}
		desc, _ := fn.Str("description")
		var params any = map[string]any{"type": "object", "properties": map[string]any{}}
		if rawParams := fn.Get("parameters"); rawParams != nil {
			b, err := jsonx.Marshal(rawParams)
			if err != nil {
				return nil, err
			}
			var decoded any
			if json.Unmarshal(b, &decoded) == nil && decoded != nil {
				params = decoded
			}
		}
		out = append(out, map[string]any{
			"type":        "function",
			"name":        name,
			"description": desc,
			"parameters":  params,
		})
	}
	return out, nil
}

func mapThinkingLevel(src *jsonx.Obj) string {
	effort, _ := src.Str("reasoning_effort")
	if effort == "" {
		if r := asObj(src.Get("reasoning")); r != nil {
			effort, _ = r.Str("effort")
		}
	}
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "none", "minimal":
		return "minimal"
	case "low":
		return "low"
	case "medium":
		return "medium"
	case "high", "xhigh", "max":
		return "high"
	default:
		return ""
	}
}

func mapToolChoice(raw any) any {
	switch v := raw.(type) {
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "auto":
			return "auto"
		case "none":
			return "none"
		case "required", "any":
			return "any"
		}
	default:
		obj := asObj(raw)
		if obj == nil {
			return nil
		}
		var name string
		if fn := asObj(obj.Get("function")); fn != nil {
			name, _ = fn.Str("name")
		} else {
			name, _ = obj.Str("name")
		}
		if name != "" {
			return map[string]any{
				"allowed_tools": map[string]any{
					"mode":  "any",
					"tools": []string{name},
				},
			}
		}
	}
	return nil
}

func parseArgumentsObject(raw any) any {
	switch v := raw.(type) {
	case nil:
		return map[string]any{}
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return map[string]any{}
		}
		var obj map[string]any
		if json.Unmarshal([]byte(trimmed), &obj) == nil && obj != nil {
			return obj
		}
		var anyVal any
		if json.Unmarshal([]byte(trimmed), &anyVal) == nil && anyVal != nil {
			return anyVal
		}
		return map[string]any{}
	default:
		b, err := jsonx.Marshal(v)
		if err != nil {
			return map[string]any{}
		}
		var decoded any
		if json.Unmarshal(b, &decoded) == nil && decoded != nil {
			return decoded
		}
		return map[string]any{}
	}
}

func lowerToolResultValue(raw any) any {
	switch v := raw.(type) {
	case nil:
		return ""
	case string:
		trimmed := strings.TrimSpace(v)
		if strings.HasPrefix(trimmed, "{") {
			var obj map[string]any
			if json.Unmarshal([]byte(trimmed), &obj) == nil && obj != nil {
				return obj
			}
		}
		return v
	case []any:
		parts, err := lowerUserParts(v)
		if err == nil && len(parts) > 0 {
			return parts
		}
		return flattenText(v)
	default:
		b, err := jsonx.Marshal(v)
		if err != nil {
			return ""
		}
		var obj map[string]any
		if json.Unmarshal(b, &obj) == nil && obj != nil {
			return obj
		}
		return string(b)
	}
}

func flattenText(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			p := asObj(item)
			if p == nil {
				continue
			}
			if s, ok := p.Str("text"); ok && s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func escapeSystemUpdate(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

func extractStops(raw any) []string {
	switch v := raw.(type) {
	case string:
		if v != "" {
			return []string{v}
		}
	case []any:
		var out []string
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func guessImageMIME(u string) string {
	low := strings.ToLower(u)
	switch {
	case strings.Contains(low, ".png"):
		return "image/png"
	case strings.Contains(low, ".webp"):
		return "image/webp"
	case strings.Contains(low, ".gif"):
		return "image/gif"
	default:
		return "image/jpeg"
	}
}

func asObj(v any) *jsonx.Obj {
	switch x := v.(type) {
	case *jsonx.Obj:
		return x
	case map[string]any:
		o := jsonx.NewObj()
		for k, val := range x {
			o.Set(k, val)
		}
		return o
	}
	return nil
}

func strVal(v any) string {
	s, _ := v.(string)
	return s
}

func intField(o *jsonx.Obj, key string) (int64, bool) {
	v, ok := o.Lookup(key)
	if !ok || v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		return int64(x), true
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(f), true
		}
	}
	return 0, false
}

func floatField(o *jsonx.Obj, key string) (float64, bool) {
	v, ok := o.Lookup(key)
	if !ok || v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}
