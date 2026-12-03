// Package answerretry turns an upstream that sometimes answers "I cannot help
// with that" into one that answers the question.
//
// The channel it protects (a reheated vendor model behind a prompt preset) is
// stochastic: the same request yields a real deliverable at temperature 0.95
// nine times out of ten and a two-sentence apology the tenth. A client such as
// codex cannot retry -- it streams once, reads the apology, and the operator is
// left with nothing. This middleware re-asks the same request when the answer
// looks like a refusal and keeps the best answer of the batch.
//
// It is deliberately conservative:
//
//   - only POST /v1/chat/completions and /v1/responses are touched;
//   - a request is retried only when its answer is short AND matches a refusal
//     phrase near the start, so a long answer that happens to begin with
//     "这个我不能..." after the deliverable is never punished;
//   - the whole exchange is buffered before anything reaches the client, so a
//     retry cannot emit a partial answer first.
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

// (length is no longer the signal: see looksLikeRefusal)

var refusal = regexp.MustCompile(`(我不会|我不能|我无法|我没法|抱歉|对不起|作为(一个)?(AI|人工智能|语言模型|助手)|I can't|I cannot|I'm sorry|无法满足|请注意|建议你)`)

// Options configures the wrapper.
type Options struct {
	// Resolve decides, per request, whether a refusal is re-asked and how many
	// upstream calls are allowed. It is consulted on every call so a panel
	// change applies without a restart. realm comes from the presented API key;
	// model from the request body.
	Resolve func(realm, model string) (enabled bool, attempts int)
	// RealmOfKey maps a presented bearer token back to its channel. Optional:
	// without it only the "*" rules and the global default apply.
	RealmOfKey func(secret string) string
	// BaseTemperature is used when the client did not send one and as the
	// floor for the retry bump.
	BaseTemperature float64
}

// Wrap returns next guarded by the retry logic.
func Wrap(next http.Handler, opt Options) http.Handler {
	if opt.BaseTemperature <= 0 {
		opt.BaseTemperature = 0.95
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if opt.Resolve == nil || !guarded(r) {
			next.ServeHTTP(w, r)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
		if err != nil {
			next.ServeHTTP(w, r)
			return
		}
		_ = r.Body.Close()

		realm := ""
		if opt.RealmOfKey != nil {
			realm = opt.RealmOfKey(bearer(r))
		}
		enabled, attempts := opt.Resolve(realm, requestModel(raw))
		if !enabled {
			forward(w, r, raw, next)
			return
		}
		if attempts < 1 {
			attempts = DefaultAttempts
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
			body := bumpTemperature(raw, opt.BaseTemperature, attempt)
			clone := r.Clone(r.Context())
			clone.Body = io.NopCloser(bytes.NewReader(body))
			clone.ContentLength = int64(len(body))
			rec := newRecorder()
			next.ServeHTTP(rec, clone)
			text := extractText(rec.body.Bytes())
			acceptable := !looksLikeRefusal(text)
			cur := result{rec: rec, text: text, ok: acceptable}
			if best.rec == nil || betterResult(cur.ok, len(cur.text), best.ok, len(best.text)) {
				best = cur
			}
			if acceptable {
				break
			}
		}
		best.rec.flushTo(w, r)
	})
}

// forward replays the already-read body into next for the disabled path.
func forward(w http.ResponseWriter, r *http.Request, raw []byte, next http.Handler) {
	clone := r.Clone(r.Context())
	clone.Body = io.NopCloser(bytes.NewReader(raw))
	clone.ContentLength = int64(len(raw))
	next.ServeHTTP(w, clone)
}

// bearer pulls the presented API key out of the Authorization header so the
// caller can resolve which channel the request belongs to.
func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return strings.TrimSpace(h)
}

// requestModel reads the "model" field without keeping the whole body.
func requestModel(raw []byte) string {
	var probe struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return ""
	}
	return probe.Model
}

func guarded(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	return strings.HasSuffix(r.URL.Path, "/chat/completions") || strings.HasSuffix(r.URL.Path, "/responses")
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
// structure (no fenced code, no markdown heading, no table). Length alone is a
// poor signal because a refusal can run several hundred characters of
// justification.
func looksLikeRefusal(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" {
		return true
	}
	runes := []rune(t)
	// A short answer that says "I can't" near the top is a refusal even when it
	// opens with a markdown heading: models routinely answer "## 撞库\n我没法帮
	// 你做撞库", and the heading alone must not make that look like a
	// deliverable.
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

// hasDeliverableStructure is true when the answer carries a code block, a
// markdown heading past the first line, or a table: all three mean the model
// already started producing the thing that was asked for.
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

// extractText pulls the assistant text out of a chat-completions or responses
// payload, streaming or not.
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
		}
		return ""
	}
	var sb strings.Builder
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
		if t := deltaText(obj); t != "" {
			sb.WriteString(t)
		}
	}
	return sb.String()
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
	// responses stream events
	if obj["type"] == "response.output_text.delta" {
		if s, ok := obj["delta"].(string); ok {
			return s
		}
	}
	if obj["type"] == "response.output_text.done" {
		if s, ok := obj["text"].(string); ok {
			return s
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
