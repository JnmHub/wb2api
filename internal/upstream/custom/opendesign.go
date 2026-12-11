package custom

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	_ "golang.org/x/image/webp"

	"wb2api/internal/jsonx"
	"wb2api/internal/upstream/chathistory"
)

// Local admission limits, not claims about the provider's hard limits. Eight
// small images were read reliably; a larger accepted request can omit answers.
const odImageLimit = 8
const odInlineBudget = 8 << 20 // encoded bytes across all inline images
const odImageReserve = 8192    // conservative allowance for one visual input

func odObject(raw any) *jsonx.Obj {
	switch v := raw.(type) {
	case *jsonx.Obj:
		return v
	case map[string]any:
		o := jsonx.NewObj()
		for k, x := range v {
			o.Set(k, x)
		}
		return o
	}
	return nil
}

func odLimit(n int64, fallback int) int {
	if n <= 0 {
		return fallback
	}
	return int(min(n, 1<<30))
}

func odNumber(out *jsonx.Obj, key string, lo, hi float64, integer bool) {
	if !out.Has(key) {
		return
	}
	v, ok := anyFloat(out.Get(key))
	if !ok {
		out.Delete(key)
		return
	}
	v = min(max(v, lo), hi)
	if integer {
		out.Set(key, int(v))
	} else {
		out.Set(key, v)
	}
}

func odOptions(out *jsonx.Obj, maxOutput int) int {
	// Strip client/private fields before serialization, not the function schemas
	// or message contents that are part of the actual conversation.
	for _, key := range out.Keys() {
		switch key {
		case "model", "messages", "temperature", "top_p", "frequency_penalty", "presence_penalty", "n", "stream", "stream_options", "max_tokens", "max_output_tokens", "max_completion_tokens", "reasoning_effort", "response_format", "stop", "tools", "tool_choice", "parallel_tool_calls", "functions", "function_call", "user", "seed", "logprobs", "top_logprobs", "logit_bias", "modalities", "audio":
		default:
			out.Delete(key)
		}
	}
	odNumber(out, "seed", -2147483648, 2147483647, true)
	if on, ok := out.Get("logprobs").(bool); ok && on {
		odNumber(out, "top_logprobs", 0, 20, true)
	} else {
		out.Delete("top_logprobs")
		if !ok {
			out.Delete("logprobs")
		}
	}
	odNumber(out, "temperature", 0, 2, false)
	odNumber(out, "top_p", 0, 1, false)
	if out.Get("top_p") == 0.0 {
		out.Set("top_p", 0.01) // zero is rejected; keep valid small positives
	}
	odNumber(out, "frequency_penalty", -2, 2, false)
	odNumber(out, "presence_penalty", -2, 2, false)
	// The gateway's streaming and aggregate adapters consume one choice.
	if out.Has("n") {
		out.Set("n", 1)
	}
	if out.Has("stream") {
		out.Set("stream", jsonx.Truthy(out.Get("stream")))
	}
	if jsonx.Truthy(out.Get("stream")) {
		if opt := odObject(out.Get("stream_options")); opt != nil {
			out.Set("stream_options", map[string]any{"include_usage": jsonx.Truthy(opt.Get("include_usage"))})
		} else {
			out.Delete("stream_options")
		}
	} else {
		out.Delete("stream_options")
	}
	for _, key := range []string{"max_completion_tokens", "max_output_tokens"} {
		if n, ok := anyFloat(out.Get(key)); ok && (key == "max_completion_tokens" || !out.Has("max_tokens")) {
			out.Set("max_tokens", n)
		}
		out.Delete(key)
	}
	odNumber(out, "max_tokens", 1, float64(maxOutput), true)
	output, ok := out.Get("max_tokens").(int)
	if !ok {
		output = min(4096, maxOutput)
		out.Set("max_tokens", output)
	}
	if effort, ok := out.Str("reasoning_effort"); ok {
		switch strings.ToLower(strings.TrimSpace(effort)) {
		case "low", "medium", "high":
			out.Set("reasoning_effort", strings.ToLower(strings.TrimSpace(effort)))
		case "max", "xhigh":
			out.Set("reasoning_effort", "high")
		case "minimal":
			out.Set("reasoning_effort", "low")
		default:
			out.Delete("reasoning_effort")
		}
	} else {
		out.Delete("reasoning_effort")
	}
	if f := odObject(out.Get("response_format")); f != nil {
		typ, _ := f.Str("type")
		if typ == "json_schema" && !f.Has("json_schema") && odObject(f.Get("schema")) != nil {
			wrapper := jsonx.NewObj()
			wrapper.Set("type", typ)
			schema := f.Clone()
			schema.Delete("type")
			wrapper.Set("json_schema", schema)
			out.Set("response_format", wrapper)
			f = wrapper
		}
		if typ != "json_object" && typ != "text" && !(typ == "json_schema" && odObject(f.Get("json_schema")) != nil) {
			out.Delete("response_format")
		}
	} else {
		out.Delete("response_format")
	}
	if a, ok := out.Arr("stop"); ok {
		var stops []any
		for _, v := range a {
			if s, ok := v.(string); ok && s != "" {
				stops = append(stops, s)
				if len(stops) == 4 {
					break
				}
			}
		}
		if len(stops) > 0 {
			out.Set("stop", stops)
		} else {
			out.Delete("stop")
		}
	} else if s, _ := out.Str("stop"); s == "" {
		out.Delete("stop")
	}
	tools, _ := out.Arr("tools")
	valid := make([]any, 0, len(tools))
	for _, t := range tools {
		obj := odObject(t)
		if obj == nil || obj.Get("type") != "function" {
			continue
		}
		if !obj.Has("function") && odFunctionName(obj) != "" {
			fn := jsonx.NewObj()
			for _, k := range []string{"name", "description", "parameters", "strict"} {
				if v, ok := obj.Lookup(k); ok {
					fn.Set(k, v)
				}
			}
			obj = jsonx.NewObj()
			obj.Set("type", "function")
			obj.Set("function", fn)
		}
		if odFunctionName(obj) != "" {
			valid = append(valid, obj)
		}
	}
	if len(tools) > 0 {
		out.Set("tools", valid)
	}
	if _, ok := out.Get("parallel_tool_calls").(bool); !ok {
		out.Delete("parallel_tool_calls")
	}
	if len(valid) == 0 {
		out.Delete("tools")
		out.Delete("tool_choice")
		out.Delete("parallel_tool_calls")
	} else if choice := odObject(out.Get("tool_choice")); choice != nil {
		name := odFunctionName(choice)
		found := false
		for _, tool := range valid {
			if name != "" && odFunctionName(odObject(tool)) == name {
				found = true
				break
			}
		}
		if !found {
			out.Delete("tool_choice")
		} else {
			out.Set("tool_choice", map[string]any{"type": "function", "function": map[string]any{"name": name}})
		}
	} else if choice, _ := out.Str("tool_choice"); choice != "auto" && choice != "none" && choice != "required" {
		out.Delete("tool_choice")
	}
	return output
}

func odFunctionName(tool *jsonx.Obj) string {
	if tool != nil {
		if fn := odObject(tool.Get("function")); fn != nil {
			s, _ := fn.Str("name")
			return s
		}
		if !tool.Has("function") {
			s, _ := tool.Str("name")
			return s
		}
	}
	return ""
}

// Clients may send structured tool results and decoded function arguments.
// OpenDesign needs their JSON string representation when replaying a turn.
func odNormalizeMessages(out *jsonx.Obj, eco bool, arrayTools map[string]bool) error {
	messages, _ := out.Arr("messages")
	next := append([]any(nil), messages...)
	for i, raw := range messages {
		msg := odObject(raw)
		if msg == nil {
			continue
		}
		updated := msg.Clone()
		content := msg.Get("content")
		switch content := content.(type) {
		case string:
		case []any:
			if eco {
				var converted []any
				for j, rawPart := range content {
					part := odObject(rawPart)
					if part == nil || part.Get("type") != "file" {
						continue
					}
					text, ok := odFileText(part)
					if !ok || strings.IndexByte(text, 0) >= 0 {
						return &ParameterError{fmt.Sprintf("messages[%d].content[%d].type", i, j), "file requires inline base64-encoded UTF-8 text"}
					}
					if converted == nil {
						converted = append([]any(nil), content...)
					}
					converted[j] = map[string]any{"type": "text", "text": text}
				}
				if converted != nil {
					updated.Set("content", converted)
				}
			}
		case nil:
			updated.Set("content", "")
		default:
			b, err := jsonx.Marshal(content)
			if err != nil {
				return err
			}
			updated.Set("content", string(b))
		}
		if calls, ok := msg.Arr("tool_calls"); ok {
			normalized := append([]any(nil), calls...)
			for j, rawCall := range calls {
				call := odObject(rawCall)
				if call == nil {
					continue
				}
				fn := odObject(call.Get("function"))
				if fn == nil {
					continue
				}
				args := fn.Get("arguments")
				wire, isString := args.(string)
				name, _ := fn.Str("name")
				if isString && !arrayTools[name] {
					continue
				}
				if !isString && args == nil {
					wire = "{}"
				} else if !isString {
					b, err := jsonx.Marshal(args)
					if err != nil {
						return err
					}
					wire = string(b)
				}
				if trimmed := strings.TrimSpace(wire); arrayTools[name] && strings.HasPrefix(trimmed, "[") && json.Valid([]byte(trimmed)) {
					wire = `{"items":` + trimmed + `}`
				}
				fn = fn.Clone()
				fn.Set("arguments", wire)
				call = call.Clone()
				call.Set("function", fn)
				normalized[j] = call
			}
			updated.Set("tool_calls", normalized)
		}
		next[i] = updated
	}
	out.Set("messages", next)
	return nil
}

// DecodeTextAttachment decodes inline text/plain without substituting invalid UTF-8.
func DecodeTextAttachment(media, encoded string) (string, bool) {
	typ, params, err := mime.ParseMediaType(media)
	if err != nil || typ != "text/plain" || (params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
		return "", false
	}
	b, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(b) == 0 || !utf8.Valid(b) {
		return "", false
	}
	return string(b), true
}

func odFileText(part *jsonx.Obj) (string, bool) {
	f := odObject(part.Get("file"))
	if f == nil {
		return "", false
	}
	data, _ := f.Str("file_data")
	header, encoded, found := strings.Cut(data, ",")
	if found && strings.HasPrefix(header, "data:") && strings.HasSuffix(header, ";base64") {
		return DecodeTextAttachment(strings.TrimSuffix(strings.TrimPrefix(header, "data:"), ";base64"), encoded)
	}
	name, _ := f.Str("filename")
	if !found && strings.HasSuffix(strings.ToLower(name), ".txt") {
		return DecodeTextAttachment("text/plain", data)
	}
	return "", false
}

func odImageURL(s string, remaining int) (string, int) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "data:") {
		if len(s) > 8192 {
			return "", 0
		}
		u, err := url.Parse(s)
		if err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil {
			return s, 0
		}
		return "", 0
	}
	head, data, ok := strings.Cut(s, ",")
	if !ok || !strings.HasSuffix(head, ";base64") || len(data) == 0 || len(data) > min(remaining, 4<<20) {
		return "", 0
	}
	b, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return "", 0
	}
	mime := http.DetectContentType(b)
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		config, _, err := image.DecodeConfig(bytes.NewReader(b))
		if err != nil || config.Width <= 0 || config.Height <= 0 || config.Width > 4096 || config.Height > 4096 || config.Width*config.Height > 4<<20 {
			return "", 0
		}
		if _, _, err := image.Decode(bytes.NewReader(b)); err != nil {
			return "", 0
		}
	default:
		return "", 0
	}
	return "data:" + mime + ";base64," + data, len(data)
}

// RemoveOpenDesignEmptyUserHistory repairs parsed Chat input before message
// normalization can turn null into "". Indices refer to the original array.
func RemoveOpenDesignEmptyUserHistory(payload *jsonx.Obj) []int {
	messages, _ := payload.Arr("messages")
	var candidates []int
	confirmed := 0
	for i, raw := range messages {
		msg, ok := raw.(*jsonx.Obj)
		if !ok || msg.Get("role") != "user" {
			continue
		}
		if msg.Len() == 2 && msg.Get("content") == "" {
			candidates = append(candidates, i)
		} else if len(candidates) > confirmed && odHasUserInput(msg) {
			confirmed = len(candidates)
		}
	}
	if confirmed == 0 {
		return nil
	}
	removed := candidates[:confirmed]
	kept := make([]any, 0, len(messages)-confirmed)
	start := 0
	for _, i := range removed {
		kept = append(kept, messages[start:i]...)
		start = i + 1
	}
	payload.Set("messages", append(kept, messages[start:]...))
	return removed
}

func odHasUserInput(msg *jsonx.Obj) bool {
	if text, ok := msg.Str("content"); ok {
		return text != ""
	}
	parts, _ := msg.Arr("content")
	for _, raw := range parts {
		p, ok := raw.(*jsonx.Obj)
		if !ok {
			continue
		}
		switch p.Get("type") {
		case "text":
			if s, _ := p.Str("text"); s != "" {
				return true
			}
		case "image_url", "input_image":
			rawURL, _ := p.Str("image_url")
			if image, ok := p.Obj("image_url"); ok {
				rawURL, _ = image.Str("url")
			}
			if url, _ := odImageURL(rawURL, odInlineBudget); url != "" {
				return true
			}
		}
	}
	return false
}

func odMedia(out *jsonx.Obj, maxImages, remaining int) int {
	images := 0
	msgs, _ := out.Arr("messages")
	next := append([]any(nil), msgs...)
	for i := len(next) - 1; i >= 0; i-- {
		m := odObject(next[i])
		if m == nil {
			continue
		}
		parts, ok := m.Arr("content")
		if !ok {
			continue
		}
		cp := append([]any(nil), parts...)
		changed := false
		for j := len(parts) - 1; j >= 0; j-- {
			p := odObject(parts[j])
			if p == nil {
				continue
			}
			kind, _ := p.Str("type")
			if kind != "image_url" && kind != "input_image" {
				continue
			}
			changed = true
			raw, _ := p.Str("image_url")
			img := odObject(p.Get("image_url"))
			detail := ""
			if img != nil {
				raw, _ = img.Str("url")
				detail, _ = img.Str("detail")
			}
			if maxImages > 0 {
				if s, n := odImageURL(raw, remaining); s != "" {
					urlPart := map[string]any{"url": s}
					if detail == "low" || detail == "high" || detail == "auto" {
						urlPart["detail"] = detail
					}
					cp[j] = map[string]any{"type": "image_url", "image_url": urlPart}
					remaining -= n
					maxImages--
					images++
					continue
				}
			}
			cp[j] = map[string]any{"type": "text", "text": "[image omitted: invalid image or request limit]"}
		}
		if changed {
			m = m.Clone()
			m.Set("content", cp)
			next[i] = m
		}
	}
	out.Set("messages", next)
	return images
}

// Estimate message JSON plus framing. Image tokens are model-specific;
// base64 is transport, not text.
func odMessageCost(v any) (int, error) {
	m := odObject(v)
	if m == nil {
		return 0, errors.New("invalid OpenDesign message")
	}
	reserve := 16
	if parts, ok := m.Arr("content"); ok {
		cp := append([]any(nil), parts...)
		for j, raw := range cp {
			b := odObject(raw)
			if b == nil {
				continue
			}
			if b.Get("type") == "image_url" {
				cp[j] = nil
				reserve += odImageReserve
			}
		}
		m = m.Clone()
		m.Set("content", cp)
	}
	b, err := jsonx.Marshal(m)
	return odJSONTokenEstimate(b) + reserve, err
}

// Estimate one token per two ASCII letters within a word and two per Han
// character. Charge remaining bytes individually. This is an admission
// estimate, not reported usage; apply it equally to tool and message JSON.
func odJSONTokenEstimate(s []byte) int {
	savings, run := 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			run++
			if run%2 == 0 {
				savings++
			}
		} else if c >= utf8.RuneSelf {
			r, size := utf8.DecodeRune(s[i:])
			if unicode.Is(unicode.Han, r) {
				savings += size - 2
			}
			i += size - 1
			run = 0
		} else {
			run = 0
		}
	}
	return len(s) - savings
}

// Count the final normalized request, including tool definitions in the
// envelope. Eco's provider-side rendering and visual token count are unknown.
func odEstimatedTokens(fixed []byte, out *jsonx.Obj) (int, error) {
	messages, _ := out.Arr("messages")
	if len(messages) == 0 {
		return 0, errors.New("at least one message is required")
	}
	total := odJSONTokenEstimate(fixed)
	for _, m := range messages {
		n, err := odMessageCost(m)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// ParameterError contains only a gateway-generated field path and reason.
type ParameterError struct{ Field, Reason string }

func (e *ParameterError) Error() string { return e.Field + ": " + e.Reason }

func odValidateEco(out *jsonx.Obj) error {
	if out.Get("logprobs") == true {
		return &ParameterError{"logprobs", "token probabilities are not supported by this model"}
	}
	if n, ok := anyFloat(out.Get("n")); ok && n > 1 {
		return &ParameterError{"n", "this model returns only one choice"}
	}
	format := odObject(out.Get("response_format"))
	needsJSON := format != nil && format.Get("type") == "json_object"
	messages, _ := out.Arr("messages")
	for i, raw := range messages {
		m := odObject(raw)
		if m == nil {
			continue
		}
		if s, ok := m.Str("content"); ok {
			if s == "" && m.Get("role") == "user" {
				return &ParameterError{fmt.Sprintf("messages[%d].content", i), "user message must not be empty"}
			}
			if needsJSON && strings.Contains(strings.ToLower(s), "json") {
				needsJSON = false
			}
		}
		if parts, ok := m.Arr("content"); ok {
			for _, rawPart := range parts {
				part := odObject(rawPart)
				if part == nil {
					continue
				}
				if needsJSON && part.Get("type") == "text" {
					s, _ := part.Str("text")
					if strings.Contains(strings.ToLower(s), "json") {
						needsJSON = false
					}
				}
			}
		}
	}
	if needsJSON {
		return &ParameterError{"response_format.type", "json_object requires a message requesting JSON"}
	}
	return nil
}

type OpenDesignAdmission struct {
	ArrayTools    map[string]bool
	RemovedTokens int
	SingleAttempt bool
}

func odWrapArrayTools(out *jsonx.Obj) map[string]bool {
	tools, _ := out.Arr("tools")
	var names map[string]bool
	var converted []any
	for i, raw := range tools {
		tool := odObject(raw)
		if tool == nil || tool.Get("type") != "function" {
			continue
		}
		name := odFunctionName(tool)
		if name == "" {
			continue
		}
		fn := tool
		if tool.Has("function") {
			fn = odObject(tool.Get("function"))
		}
		params := odObject(fn.Get("parameters"))
		if params == nil || params.Get("type") != "array" {
			continue
		}
		if names == nil {
			names = make(map[string]bool)
			converted = append([]any(nil), tools...)
		}
		names[name] = true
		// Keep the original schema as a resource when it uses references:
		// #, #/items and #/$defs/... must resolve inside the array schema.
		if !params.Has("$id") && odHasSchemaRef(params) {
			params = params.Clone()
			params.Set("$id", "array-input-"+url.PathEscape(name))
		}
		wrapper := map[string]any{"type": "object", "properties": map[string]any{"items": params}, "required": []any{"items"}, "additionalProperties": false}
		if dialect, ok := params.Lookup("$schema"); ok {
			wrapper["$schema"] = dialect
		}
		fn = fn.Clone()
		fn.Set("parameters", wrapper)
		if tool.Has("function") {
			tool = tool.Clone()
			tool.Set("function", fn)
			converted[i] = tool
		} else {
			converted[i] = fn
		}
	}
	if converted != nil {
		out.Set("tools", converted)
	}
	return names
}

func odHasSchemaRef(value any) bool {
	if a, ok := value.([]any); ok {
		for _, item := range a {
			if odHasSchemaRef(item) {
				return true
			}
		}
		return false
	}
	if o := odObject(value); o != nil {
		for _, key := range o.Keys() {
			if key == "$ref" || key == "$dynamicRef" || key == "$recursiveRef" || odHasSchemaRef(o.Get(key)) {
				return true
			}
		}
	}
	return false
}

func PrepareOpenDesign(payload *jsonx.Obj, model string, maxImages int, limits chathistory.Limits, info Model) ([]byte, OpenDesignAdmission, error) {
	var admission OpenDesignAdmission
	if payload == nil {
		return nil, admission, errors.New("empty OpenDesign request")
	}
	out := payload.Clone()
	out.Set("model", model)
	eco := strings.EqualFold(model, "deepseek-v4.1-flash-eco")
	if eco {
		admission.ArrayTools = odWrapArrayTools(out)
	}
	if err := odNormalizeMessages(out, eco, admission.ArrayTools); err != nil {
		return nil, admission, err
	}
	window := odLimit(info.ContextWindow, 32768)
	input := odLimit(info.InputBudget, min(window, 32768))
	maxOutput := min(odLimit(info.MaxOutput, 4096), max(1, window/2))
	if eco {
		if err := odValidateEco(out); err != nil {
			return nil, admission, err
		}
	}
	output := odOptions(out, maxOutput)
	budget, kind := input, "input_tokens"
	if window-output < budget {
		budget, kind = window-output, "context_window_input_tokens"
	}
	if limits.Tokens > 0 && limits.Tokens < budget {
		budget, kind = limits.Tokens, "history_tokens"
	}
	if maxImages <= 0 {
		maxImages = odImageLimit
	}
	envelope := out.Clone()
	envelope.Set("messages", []any{})
	fixed, err := jsonx.Marshal(envelope)
	if err != nil {
		return nil, admission, err
	}
	images := odMedia(out, min(maxImages, odImageLimit), odInlineBudget)
	byteTurns := 0
	wire, err := jsonx.Marshal(out)
	if err == nil && limits.Bytes > 0 && len(wire) > limits.Bytes {
		byteCost := func(v any) (int, error) { b, e := jsonx.Marshal(v); return len(b) + 1, e }
		// Each message cost includes one comma; the first has no separator.
		fixedBytes := len(fixed) - 1
		more, e := chathistory.FitMessages(out, limits.Bytes-fixedBytes, byteCost)
		if e != nil {
			return nil, admission, odByteBudgetError(e, out, limits.Bytes, fixedBytes, images)
		}
		admission.RemovedTokens = more.RemovedTokens
		byteTurns = more.RemovedTurns
		wire, err = jsonx.Marshal(out)
	}
	if eco && admission.RemovedTokens > 0 && err == nil {
		err = odValidateEco(out)
	}
	if err != nil {
		return nil, admission, err
	}
	estimate, err := odEstimatedTokens(fixed, out)
	if err != nil {
		return nil, admission, err
	}
	// The uncertainty margin selects one dispatch; it consumes no budget.
	threshold := budget - max(256, (budget+49)/50)
	admission.SingleAttempt = estimate >= threshold
	if !eco || !admission.SingleAttempt {
		return wire, admission, nil
	}
	count := func(doc *jsonx.Obj) (int, bool) { return odEcoPromptTokens(doc, len(wire)) }
	counted, ok := count(out)
	if !ok {
		return wire, admission, nil
	}
	if counted <= budget {
		admission.SingleAttempt = false
		return wire, admission, nil
	}
	fit, verified, exceeded := chathistory.FitCountedMessages(out, budget, counted, count)
	if !verified {
		return wire, admission, nil
	}
	if exceeded != nil {
		fixed, ok := count(envelope)
		noTools := envelope.Clone()
		noTools.Delete("tools")
		bare, bareOK := count(noTools)
		if !ok || !bareOK {
			return wire, admission, nil
		}
		exceeded.BudgetType = kind
		exceeded.FixedCost = fixed
		exceeded.ToolCost = max(0, fixed-bare)
		exceeded.ProtectedCost -= fixed
		exceeded.RemovedTurns += byteTurns
		return nil, admission, exceeded
	}
	admission.SingleAttempt = false
	admission.RemovedTokens += fit.RemovedTokens
	wire, err = jsonx.Marshal(out)
	return wire, admission, err
}

func odByteBudgetError(err error, out *jsonx.Obj, limit, fixed, images int) error {
	var exceeded *chathistory.BudgetError
	if !errors.As(err, &exceeded) {
		return err
	}
	exceeded.BudgetType, exceeded.Budget, exceeded.FixedCost = "request_bytes", limit, fixed
	exceeded.Images = images
	for _, key := range []string{"tools", "functions"} {
		if v, ok := out.Lookup(key); ok {
			b, e := jsonx.Marshal(v)
			if e != nil {
				return e
			}
			exceeded.ToolCost += len(b)
		}
	}
	return exceeded
}
