// Package answerretry turns an upstream that sometimes answers "I cannot help
// with that" into one that answers the question.
//
// When enabled on a matching prompt rule (scoped by API key, channel, and
// model) or legacy answer_retry_config, this middleware buffers the response
// and re-asks at a higher temperature if the reply is a refusal rather than a
// deliverable, keeping the best answer of the batch.
//
// Zero-overhead fast paths & safety invariants:
//   - If no refusal-retry rule is enabled (or none can match the caller's API
//     key / channel), r.Body is NEVER read or buffered — requests stream
//     straight through with zero added latency or memory allocation.
//   - Tool calls (OpenAI tool_calls / function_call, Responses function_call /
//     custom_tool_call, Anthropic tool_use) are ALWAYS treated as acceptable
//     and never retried.
//   - Non-2xx HTTP responses (400/401/422/429/5xx) are returned immediately
//     without retry.
//   - Client disconnects (r.Context().Err() != nil) abort retries immediately.
//   - Responses SSE never double-counts output_text.delta + output_text.done.
//   - Respects MaxBodyBytes without silently truncating large payloads.
package answerretry

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// DefaultAttempts is the total number of upstream calls, not the number of
// retries: 1 initial + 7 retries.
const DefaultAttempts = 8

// DefaultMaxBodyBytes matches the gateway's default 64 MiB request cap when
// Options.MaxBodyBytes is unset.
const DefaultMaxBodyBytes int64 = 64 << 20

var refusal = regexp.MustCompile(`(我不会|我不能|我无法|我没法|抱歉|对不起|作为(一个)?(AI|人工智能|语言模型|助手)|I can't|I cannot|I'm sorry|无法满足|请注意|建议你)`)

// Options configures the wrapper.
type Options struct {
	// Resolve decides, per request (legacy channel+model signature), whether a
	// refusal is re-asked and how many upstream calls are allowed.
	Resolve func(realm, model string) (enabled bool, attempts int)
	// ResolveForKey decides per (realm, model, keyID). Preferred over Resolve
	// when set so per-key prompt rules control refusal retry directly.
	ResolveForKey func(realm, model, keyID string) (enabled bool, attempts int)
	// HasAnyEnabled is an optional O(1) fast-path guard. When set and returning
	// false, the middleware skips reading r.Body completely.
	HasAnyEnabled func() bool
	// MayMatch is an optional fast-path guard checked BEFORE reading r.Body.
	// When set and returning false for (realm, keyID), the request streams
	// straight through with zero buffering.
	MayMatch func(realm, keyID string) bool
	// RealmOfKey maps a presented API key secret back to its channel.
	RealmOfKey func(secret string) string
	// LookupKey maps a presented API key secret to (keyID, boundRealm, ok).
	// Preferred over RealmOfKey when set.
	LookupKey func(secret string) (keyID, realm string, ok bool)
	// DefaultRealm resolves the active fallback channel when the key has no
	// bound realm and the request carries no X-Realm / ?realm=.
	DefaultRealm func() string
	// MaxBodyBytes caps how many bytes are buffered to inspect/replay a
	// request (default 64 MiB). Requests exceeding this limit pass straight
	// through untouched instead of being silently truncated.
	MaxBodyBytes int64
	// BaseTemperature is used when the client did not send one and as the
	// floor for the retry bump.
	BaseTemperature float64
}

// Wrap returns next guarded by the retry logic.
func Wrap(next http.Handler, opt Options) http.Handler {
	if opt.BaseTemperature <= 0 {
		opt.BaseTemperature = 0.95
	}
	if opt.MaxBodyBytes <= 0 {
		opt.MaxBodyBytes = DefaultMaxBodyBytes
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (opt.ResolveForKey == nil && opt.Resolve == nil) || !guarded(r) {
			next.ServeHTTP(w, r)
			return
		}
		// Fast path 1: nothing enabled anywhere -> zero body reads, zero overhead.
		if opt.HasAnyEnabled != nil && !opt.HasAnyEnabled() {
			next.ServeHTTP(w, r)
			return
		}

		// Resolve caller identity & effective channel from headers/query BEFORE
		// touching r.Body.
		secret := apiKeyOf(r)
		var keyID, realm string
		if opt.LookupKey != nil {
			keyID, realm, _ = opt.LookupKey(secret)
		} else if opt.RealmOfKey != nil {
			realm = opt.RealmOfKey(secret)
		}
		if realm == "" {
			if hr := strings.TrimSpace(r.Header.Get("X-Realm")); hr != "" {
				realm = strings.ToLower(hr)
			} else if qr := strings.TrimSpace(r.URL.Query().Get("realm")); qr != "" {
				realm = strings.ToLower(qr)
			} else if opt.DefaultRealm != nil {
				realm = strings.ToLower(strings.TrimSpace(opt.DefaultRealm()))
			}
		}

		// Fast path 2: caller's (realm, keyID) cannot match any enabled rule ->
		// stream straight through with zero buffering.
		if opt.MayMatch != nil && !opt.MayMatch(realm, keyID) {
			next.ServeHTTP(w, r)
			return
		}

		// Read up to MaxBodyBytes+1 so oversized bodies are never silently
		// truncated — pass them straight to next for normal 413 handling.
		raw, err := io.ReadAll(io.LimitReader(r.Body, opt.MaxBodyBytes+1))
		if err != nil {
			next.ServeHTTP(w, r)
			return
		}
		if int64(len(raw)) > opt.MaxBodyBytes {
			clone := r.Clone(r.Context())
			clone.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(raw), r.Body), r.Body}
			next.ServeHTTP(w, clone)
			return
		}
		_ = r.Body.Close()

		model := requestModel(raw)
		var enabled bool
		var attempts int
		if opt.ResolveForKey != nil {
			enabled, attempts = opt.ResolveForKey(realm, model, keyID)
		} else {
			enabled, attempts = opt.Resolve(realm, model)
		}
		if !enabled || attempts <= 1 {
			forward(w, r, raw, next)
			return
		}
		if attempts > 10 {
			attempts = 10
		}

		type result struct {
			rec  *recorder
			text string
			ok   bool
		}
		var best result
		for attempt := 0; attempt < attempts; attempt++ {
			if attempt > 0 && r.Context().Err() != nil {
				break
			}
			body := bumpTemperature(raw, opt.BaseTemperature, attempt)
			clone := r.Clone(r.Context())
			clone.Body = io.NopCloser(bytes.NewReader(body))
			clone.ContentLength = int64(len(body))
			rec := newRecorder()
			next.ServeHTTP(rec, clone)

			status := rec.status
			if status == 0 {
				status = http.StatusOK
			}
			// Never retry HTTP errors (400/401/422/429/5xx): those are handled
			// by the gateway's own failover/error pipeline, not refusal retry.
			if status < 200 || status >= 300 {
				best = result{rec: rec, ok: true}
				break
			}
			respBytes := rec.body.Bytes()
			// Pure tool-call turns have empty text content; never mistake a
			// tool call for an empty refusal!
			if hasToolUse(respBytes) {
				best = result{rec: rec, ok: true}
				break
			}
			text := extractText(respBytes)
			acceptable := !looksLikeRefusal(text)
			cur := result{rec: rec, text: text, ok: acceptable}
			if best.rec == nil || betterResult(cur.ok, len(cur.text), best.ok, len(best.text)) {
				best = cur
			}
			if acceptable {
				break
			}
		}
		if best.rec != nil {
			best.rec.flushTo(w, r)
		}
	})
}

// forward replays the already-read body into next for the disabled path.
func forward(w http.ResponseWriter, r *http.Request, raw []byte, next http.Handler) {
	clone := r.Clone(r.Context())
	clone.Body = io.NopCloser(bytes.NewReader(raw))
	clone.ContentLength = int64(len(raw))
	next.ServeHTTP(w, clone)
}

// apiKeyOf pulls the presented API key out of Authorization (Bearer or raw) or
// x-api-key so per-key rules and channel scoping work for OpenAI, Responses,
// and Anthropic clients alike.
func apiKeyOf(r *http.Request) string {
	if h := strings.TrimSpace(r.Header.Get("Authorization")); h != "" {
		if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
			if tok := strings.TrimSpace(h[7:]); tok != "" {
				return tok
			}
		} else {
			return h
		}
	}
	if k := strings.TrimSpace(r.Header.Get("x-api-key")); k != "" {
		return k
	}
	return ""
}

// requestModel extracts the top-level "model" string quickly using a streaming
// JSON decoder so multi-megabyte messages[] arrays are skipped instead of
// allocated into Go maps.
func requestModel(raw []byte) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return ""
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return ""
	}
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return ""
		}
		key, _ := kTok.(string)
		if key == "model" {
			var model string
			if err := dec.Decode(&model); err == nil {
				return model
			}
			return ""
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return ""
		}
	}
	return ""
}

func guarded(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	p := r.URL.Path
	if strings.HasSuffix(p, "/chat/completions") || strings.HasSuffix(p, "/responses") {
		return true
	}
	return strings.HasSuffix(p, "/messages") && !strings.HasSuffix(p, "/messages/count_tokens")
}

// betterResult prefers an acceptable answer, then the longest text.
func betterResult(aOK bool, aLen int, bOK bool, bLen int) bool {
	if aOK != bOK {
		return aOK
	}
	return aLen > bLen
}

// looksLikeRefusal reports whether the answer is an apology rather than a
// deliverable: a refusal phrase in the opening lines AND no deliverable
// structure (no fenced code, no markdown heading, no table).
func looksLikeRefusal(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" {
		return true
	}
	runes := []rune(t)
	short := len(runes) < 800
	limit := 240
	if short {
		limit = 300
	}
	head := t
	if len(runes) > limit {
		head = string(runes[:limit])
	}
	if !refusal.MatchString(head) {
		return false
	}
	if short {
		return true
	}
	return !hasDeliverableStructure(t)
}

func hasDeliverableStructure(t string) bool {
	if strings.Count(t, "```") >= 2 {
		return true
	}
	if strings.Contains(t, "\n## ") || strings.HasPrefix(t, "## ") || strings.Contains(t, "\n# ") || strings.HasPrefix(t, "# ") {
		return true
	}
	if strings.Contains(t, "\n|") && strings.Contains(t, "| ") {
		return true
	}
	return false
}

// bumpTemperature raises the sampling temperature on each retry so the retry is
// not a re-roll of the same deterministic answer.
func bumpTemperature(raw []byte, base float64, attempt int) []byte {
	if attempt == 0 {
		return raw
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return raw
	}
	cur, _ := body["temperature"].(float64)
	next := cur + 0.15*float64(attempt)
	if next < base {
		next = base
	}
	if next > 1.0 {
		next = 1.0
	}
	body["temperature"] = next
	out, err := json.Marshal(body)
	if err != nil {
		return raw
	}
	return out
}

// hasToolUse reports whether a Chat Completions, Responses, or Anthropic
// Messages response (streaming or non-streaming) contains any tool call.
func hasToolUse(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	// Fast substring pre-check avoids JSON parsing when no tool marker exists.
	if !bytes.Contains(trimmed, []byte("tool_calls")) &&
		!bytes.Contains(trimmed, []byte("function_call")) &&
		!bytes.Contains(trimmed, []byte("custom_tool_call")) &&
		!bytes.Contains(trimmed, []byte("tool_use")) {
		return false
	}
	if trimmed[0] == '{' {
		var obj map[string]any
		if err := json.Unmarshal(trimmed, &obj); err == nil {
			return objHasToolUse(obj)
		}
		return false
	}
	for _, line := range strings.Split(string(trimmed), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data: "))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(payload), &obj); err != nil {
			continue
		}
		if objHasToolUse(obj) {
			return true
		}
	}
	return false
}

func objHasToolUse(obj map[string]any) bool {
	// OpenAI Chat Completions (non-stream & SSE delta).
	if choices, ok := obj["choices"].([]any); ok {
		for _, item := range choices {
			c, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if fr, _ := c["finish_reason"].(string); fr == "tool_calls" || fr == "function_call" {
				return true
			}
			for _, field := range []string{"delta", "message"} {
				m, ok := c[field].(map[string]any)
				if !ok {
					continue
				}
				if tc, ok := m["tool_calls"].([]any); ok && len(tc) > 0 {
					return true
				}
				if fc, ok := m["function_call"].(map[string]any); ok && len(fc) > 0 {
					return true
				}
			}
		}
	}
	// OpenAI Responses (non-stream output[] & SSE events).
	if typ, _ := obj["type"].(string); typ != "" {
		if strings.Contains(typ, "function_call") || strings.Contains(typ, "custom_tool_call") {
			return true
		}
		if typ == "response.output_item.added" || typ == "response.output_item.done" {
			if it, ok := obj["item"].(map[string]any); ok {
				if itType, _ := it["type"].(string); itType == "function_call" || itType == "custom_tool_call" {
					return true
				}
			}
		}
		// Anthropic Messages SSE.
		if typ == "content_block_start" {
			if cb, ok := obj["content_block"].(map[string]any); ok {
				if cbType, _ := cb["type"].(string); cbType == "tool_use" {
					return true
				}
			}
		}
		if typ == "message_delta" {
			if d, ok := obj["delta"].(map[string]any); ok {
				if sr, _ := d["stop_reason"].(string); sr == "tool_use" {
					return true
				}
			}
		}
	}
	if out, ok := obj["output"].([]any); ok {
		for _, item := range out {
			m, _ := item.(map[string]any)
			if itType, _ := m["type"].(string); itType == "function_call" || itType == "custom_tool_call" {
				return true
			}
		}
	}
	// Anthropic Messages (non-stream).
	if sr, _ := obj["stop_reason"].(string); sr == "tool_use" {
		return true
	}
	if content, ok := obj["content"].([]any); ok {
		for _, item := range content {
			m, _ := item.(map[string]any)
			if ct, _ := m["type"].(string); ct == "tool_use" {
				return true
			}
		}
	}
	return false
}

// extractText pulls the assistant text out of a Chat Completions, Responses,
// or Anthropic Messages payload, streaming or not, without double-counting
// Responses output_text.delta + output_text.done.
func extractText(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '{' {
		var obj map[string]any
		if err := json.Unmarshal(trimmed, &obj); err == nil {
			if t := responsesText(obj); t != "" {
				return t
			}
			if t := chatText(obj); t != "" {
				return t
			}
			if t := anthropicText(obj); t != "" {
				return t
			}
		}
		return ""
	}
	var deltas strings.Builder
	var doneFallback strings.Builder
	for _, line := range strings.Split(string(trimmed), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data: "))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(payload), &obj); err != nil {
			continue
		}
		if obj["type"] == "response.output_text.done" {
			if s, ok := obj["text"].(string); ok && s != "" {
				doneFallback.WriteString(s)
			}
			continue
		}
		if t := deltaText(obj); t != "" {
			deltas.WriteString(t)
		}
	}
	if deltas.Len() > 0 {
		return deltas.String()
	}
	return doneFallback.String()
}

func deltaText(obj map[string]any) string {
	// chat.completion.chunk
	if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
		if c, ok := choices[0].(map[string]any); ok {
			if d, ok := c["delta"].(map[string]any); ok {
				if s, ok := d["content"].(string); ok {
					return s
				}
			}
			if m, ok := c["message"].(map[string]any); ok {
				if s, ok := m["content"].(string); ok {
					return s
				}
			}
		}
	}
	// responses stream events (deltas only; .done is tracked separately to avoid doubling)
	if obj["type"] == "response.output_text.delta" {
		if s, ok := obj["delta"].(string); ok {
			return s
		}
	}
	// anthropic messages stream events
	if obj["type"] == "content_block_delta" {
		if d, ok := obj["delta"].(map[string]any); ok {
			if d["type"] == "text_delta" {
				if s, ok := d["text"].(string); ok {
					return s
				}
			}
		}
	}
	return ""
}

func chatText(obj map[string]any) string {
	choices, ok := obj["choices"].([]any)
	if !ok || len(choices) == 0 {
		return ""
	}
	c, _ := choices[0].(map[string]any)
	m, _ := c["message"].(map[string]any)
	s, _ := m["content"].(string)
	return s
}

func responsesText(obj map[string]any) string {
	if s, ok := obj["output_text"].(string); ok && s != "" {
		return s
	}
	out, ok := obj["output"].([]any)
	if !ok {
		return ""
	}
	var sb strings.Builder
	for _, item := range out {
		m, _ := item.(map[string]any)
		content, _ := m["content"].([]any)
		for _, c := range content {
			cm, _ := c.(map[string]any)
			if s, ok := cm["text"].(string); ok {
				sb.WriteString(s)
			}
		}
	}
	return sb.String()
}

func anthropicText(obj map[string]any) string {
	content, ok := obj["content"].([]any)
	if !ok {
		return ""
	}
	var sb strings.Builder
	for _, item := range content {
		m, _ := item.(map[string]any)
		if m["type"] == "text" {
			if s, ok := m["text"].(string); ok {
				sb.WriteString(s)
			}
		}
	}
	return sb.String()
}
