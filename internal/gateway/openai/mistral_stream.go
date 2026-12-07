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
	hasChoices := bytes.Contains(data, []byte(`"choices"`))
	if !hasChoices {
		// A usage-only tail frame: still worth stripping the padding field.
		if !bytes.Contains(data, []byte(`"p":`)) {
			return line
		}
		var top rawObj
		if json.Unmarshal(data, &top) != nil || top == nil {
			return line
		}
		if _, padded := top["p"]; !padded {
			return line
		}
		delete(top, "p")
		out, err := marshalNoEscape(top)
		if err != nil {
			return line
		}
		return appendSSELine(nil, out)
	}
	// Fast path: when choices contain no "message" key and every "content"
	// field already looks like a JSON string or null, decode only the top-level
	// rawObj and drop "p" without unmarshaling choices/deltas at all.
	if bytes.Contains(data, []byte(`"p":`)) && !bytes.Contains(data, []byte(`"message"`)) && contentFieldsLookSimple(data) {
		var top rawObj
		if json.Unmarshal(data, &top) != nil || top == nil {
			return line
		}
		if _, padded := top["p"]; !padded {
			return line
		}
		delete(top, "p")
		out, err := marshalNoEscape(top)
		if err != nil {
			return line
		}
		return appendSSELine(nil, out)
	}
	c, ok := parseChunk(data)
	if !ok {
		return line
	}
	if !c.normalizeMistral() {
		return line
	}
	out, err := c.encodeTracked()
	if err != nil {
		return line
	}
	return appendSSELine(nil, out)
}

// contentFieldsLookSimple reports whether every occurrence of `"content"`
// followed by `:` in data begins with a JSON string (`"`) or `null` (`n`).
// It can have false negatives (falling back to full parseChunk) but never
// false positives, so correctness is identical to full decoding.
func contentFieldsLookSimple(data []byte) bool {
	const needle = `"content"`
	b := data
	for {
		idx := bytes.Index(b, []byte(needle))
		if idx < 0 {
			return true
		}
		b = b[idx+len(needle):]
		i := 0
		for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
			i++
		}
		if i >= len(b) || b[i] != ':' {
			continue
		}
		i++
		for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
			i++
		}
		if i >= len(b) {
			return false
		}
		if b[i] != '"' && b[i] != 'n' {
			return false
		}
		b = b[i+1:]
	}
}

// flattenMistralRawDelta turns a typed-part content array (or non-string
// scalar) on a rawObj delta into the OpenAI string shape. Ordinary string or
// null deltas return false immediately with zero allocations.
func flattenMistralRawDelta(delta rawObj) bool {
	raw, ok := delta["content"]
	if !ok {
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] == '"' || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	if trimmed[0] != '[' {
		var v any
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if dec.Decode(&v) != nil {
			return false
		}
		b, err := marshalNoEscape(toStringValue(v))
		if err != nil {
			return false
		}
		delta["content"] = b
		return true
	}
	var parts []any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if dec.Decode(&parts) != nil {
		return false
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
			if segments, ok := part["thinking"].([]any); ok {
				before := reasoning.Len()
				for _, segment := range segments {
					block, _ := segment.(map[string]any)
					if block["type"] == "text" {
						text, _ := block["text"].(string)
						reasoning.WriteString(text)
					}
				}
				if reasoning.Len() > before {
					continue
				}
			}
			reasoning.WriteString(firstNonEmptyString(part, "thinking", "reasoning", "text", "content"))
		case "text", "output_text":
			answer.WriteString(firstNonEmptyString(part, "text", "content"))
		default:
			answer.WriteString(firstNonEmptyString(part, "text", "content", "thinking"))
		}
	}
	if answer.Len() == 0 {
		delete(delta, "content")
	} else if b, err := marshalNoEscape(answer.String()); err == nil {
		delta["content"] = b
	}
	if reasoning.Len() > 0 {
		native := rawStringValue(delta["reasoning_content"])
		if native == "" {
			native = rawStringValue(delta["reasoning"])
		}
		delete(delta, "reasoning")
		if b, err := marshalNoEscape(native + reasoning.String()); err == nil {
			delta["reasoning_content"] = b
		}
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
