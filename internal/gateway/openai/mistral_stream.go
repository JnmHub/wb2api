package openai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"

	"wb2api/internal/upstream/mistral"
)

// mistralStream adapts the Mistral SSE relay to a strict OpenAI client.
//
// Measured against the live upstream (2026-11-29, key mstrl_...):
//
//	data: {"choices":[{"delta":{"content":"1"},"finish_reason":null}],"p":"abc..."}
//
// Two upstream shapes break a plain byte-for-byte relay:
//
//  1. delta.content is sometimes a LIST of typed parts
//     ([{"type":"thinking","thinking":"..."},{"type":"text","text":"..."}])
//     instead of a string. An OpenAI client decodes content as a string, so an
//     array makes it fail on the first frame.
//  2. every data frame carries an undocumented "p" field whose value changes on
//     every frame. It is not part of the OpenAI schema and it defeats any
//     downstream prefix cache that hashes the raw line.
//
// The adapter flattens (1) into content + reasoning_content and drops (2). Every
// other field, event ordering and the [DONE] sentinel pass through unchanged, so
// a frame that needs no rewrite is forwarded byte-for-byte.
type mistralStream struct {
	reader  bufio.Reader
	observe func([]byte)
	scratch []byte
	frame   []byte
	readErr error
}

func mistralStreamBody(q *request, body io.Reader) io.Reader {
	if body == nil {
		return nil
	}
	if q != nil && !mistral.IsChannel(q.realm) {
		return body
	}
	observe := func([]byte) {}
	if q != nil && q.r != nil {
		observe = upstreamObserver(q.r.Context())
	}
	return &mistralStream{
		reader:  *bufio.NewReaderSize(body, sseReadBlock),
		observe: observe,
	}
}

func (s *mistralStream) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		if len(s.frame) != 0 {
			copied := copy(p[n:], s.frame)
			s.frame = s.frame[copied:]
			n += copied
			continue
		}
		if s.readErr != nil {
			if n > 0 {
				break
			}
			return 0, s.readErr
		}
		if n > 0 {
			// Deliver ready frames without waiting for the next network read.
			buffered, _ := s.reader.Peek(s.reader.Buffered())
			if bytes.IndexByte(buffered, '\n') < 0 {
				break
			}
		}
		line, err := readLine(&s.reader, &s.scratch)
		s.readErr = err
		if len(line) > 0 {
			if s.observe != nil {
				s.observe(line)
			}
			s.frame = mistralRewriteFrame(line)
		}
	}
	return n, nil
}

// mistralRewriteFrame normalises one SSE line. Anything it does not recognise
// (comments, heartbeats, blank separators, [DONE], usage-only frames) is
// returned as-is so the relay keeps its exact framing.
func mistralRewriteFrame(line []byte) []byte {
	data := sseData(line)
	if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
		return line
	}
	if !bytes.Contains(data, []byte("\"choices\"")) {
		// A usage-only tail frame: still worth stripping the padding field.
		if !bytes.Contains(data, []byte("\"p\":")) {
			return line
		}
	}
	var top map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if dec.Decode(&top) != nil || top == nil {
		return line
	}
	changed := false
	if _, padded := top["p"]; padded {
		delete(top, "p")
		changed = true
	}
	choices, _ := top["choices"].([]any)
	for i, rawChoice := range choices {
		choice, ok := rawChoice.(map[string]any)
		if !ok {
			continue
		}
		// Some upstream variants nest the text under "message" on the final
		// frame of a non-delta stream; ACP clients read it as a delta.
		if _, hasDelta := choice["delta"]; !hasDelta {
			if message, ok := choice["message"].(map[string]any); ok {
				choice["delta"] = message
				delete(choice, "message")
				changed = true
			}
		}
		delta, ok := choice["delta"].(map[string]any)
		if !ok {
			continue
		}
		if flattenMistralDelta(delta) {
			changed = true
			choices[i] = choice
		}
	}
	if !changed {
		return line
	}
	out, err := marshalNoEscape(top)
	if err != nil {
		return line
	}
	return appendSSELine(nil, out)
}

// flattenMistralDelta turns a typed-part content array into the OpenAI string
// shape. Returns whether anything changed.
//
// The mapping is the one every OpenAI-compatible client already understands:
//
//	{"type":"text","text":"..."}        -> delta.content
//	{"type":"thinking","thinking":"..."} -> delta.reasoning_content
//	{"type":"thinking","text":"..."}    -> delta.reasoning_content
//	any other part                     -> delta.content (best effort)
func flattenMistralDelta(delta map[string]any) bool {
	raw, ok := delta["content"]
	if !ok {
		return false
	}
	if s, isString := raw.(string); isString {
		_ = s
		return false
	}
	if raw == nil {
		return false
	}
	parts, isList := raw.([]any)
	if !isList {
		// A scalar that is not a string (rare, but a client would choke on it):
		// render it as text instead of forwarding the wrong type.
		delta["content"] = toStringValue(raw)
		return true
	}
	var answer, reasoning strings.Builder
	for _, item := range parts {
		part, isMap := item.(map[string]any)
		if !isMap {
			if text := toStringValue(item); text != "" {
				answer.WriteString(text)
			}
			continue
		}
		typ, _ := part["type"].(string)
		switch strings.ToLower(strings.TrimSpace(typ)) {
		case "thinking", "reasoning":
			reasoning.WriteString(firstNonEmptyString(part, "thinking", "reasoning", "text", "content"))
		case "text", "output_text":
			answer.WriteString(firstNonEmptyString(part, "text", "content"))
		default:
			answer.WriteString(firstNonEmptyString(part, "text", "content", "thinking"))
		}
	}
	if answer.Len() == 0 {
		delete(delta, "content")
	} else {
		// Plain Go values: the map is re-encoded by marshalNoEscape below, so
		// storing a json.RawMessage here would double-encode the string (and
		// turn it into base64).
		delta["content"] = answer.String()
	}
	if reasoning.Len() > 0 {
		native := rawStringValue(delta["reasoning_content"])
		if native == "" {
			native = rawStringValue(delta["reasoning"])
		}
		delete(delta, "reasoning")
		delta["reasoning_content"] = native + reasoning.String()
	}
	return true
}

// rawStringValue reads a JSON-encoded string out of a decoded value.
func rawStringValue(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.RawMessage:
		var s string
		_ = json.Unmarshal(t, &s)
		return s
	}
	return ""
}

func toStringValue(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		if t {
			return "true"
		}
		return "false"
	}
	return ""
}

func firstNonEmptyString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if s, ok := m[key].(string); ok && s != "" {
			return s
		}
	}
	return ""
}
