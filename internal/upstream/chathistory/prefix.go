package chathistory

import (
	"errors"
	"unicode"

	"wb2api/internal/jsonx"
)

type Limits struct{ Bytes, Tokens int }

// Marshal applies the prefix cap before the optional old-turn byte trim.
// The top-level object is owned by the caller; shared messages are copy-on-write.
func (l Limits) Marshal(out *jsonx.Obj, restore func(string) string) ([]byte, int, error) {
	removed := 0
	if l.Tokens > 0 {
		var err error
		removed, err = trimPrefix(out, l.Tokens, restore)
		if err != nil {
			return nil, 0, err
		}
	}
	body, err := jsonx.Marshal(out)
	if err != nil {
		return nil, 0, err
	}
	body, old, err := Apply(out, body, l.Bytes, restore)
	return body, removed + old, err
}

func trimPrefix(out *jsonx.Obj, limit int, restore func(string) string) (int, error) {
	left := limit
	for _, key := range []string{"tools", "functions"} {
		if defs, ok := out.Arr(key); ok && len(defs) > 0 {
			raw, err := jsonx.Marshal(defs)
			if err != nil {
				return 0, err
			}
			var cost promptText
			cost.add(string(raw))
			left -= cost.tokens()
		}
	}
	if left < 0 {
		return 0, errors.New("tool definitions exceed the input token limit")
	}
	msgs, _ := out.Arr("messages")
	for i, msg := range msgs {
		cost := messageTokens(msg, restore)
		if cost <= left {
			left -= cost
			continue
		}
		// Back up rather than returning a tool call without its result.
		_, crossing := historyBoundaries(msgs, restore)
		cut := i
		for cut > 0 && crossing[cut] > 0 {
			cut--
		}
		kept := append([]any(nil), msgs[:cut]...)
		removed := 0
		for _, m := range msgs[cut:] {
			removed += messageTokens(m, restore)
		}
		if cut == i && (i+1 == len(msgs) || crossing[i+1] == 0) {
			if part := partialMessage(msg, left, restore); part != nil {
				kept = append(kept, part)
				removed -= messageTokens(part, restore)
			}
		}
		if len(kept) == 0 {
			return 0, errors.New("input token limit too small to retain a message")
		}
		out.Set("messages", kept)
		return removed, nil
	}
	return 0, nil
}

func copyObject(v any) *jsonx.Obj {
	switch obj := v.(type) {
	case *jsonx.Obj:
		return obj.Clone()
	case map[string]any:
		r := jsonx.NewObj()
		for k, value := range obj {
			r.Set(k, value)
		}
		return r
	}
	return nil
}

// Retain the longest UTF-8 text prefix under the same estimator used for the
// delta. Calls and non-text blocks are indivisible; never slice serialized JSON.
func partialMessage(msg any, budget int, restore func(string) string) *jsonx.Obj {
	m := copyObject(msg)
	if m == nil || m.Has("tool_calls") || m.Has("function_call") {
		return nil
	}
	content := m.Get("content")
	used := messageMetadata(m, restore)
	left := budget - messageFramingTokens
	if used.tokens() > left {
		return nil
	}
	switch value := content.(type) {
	case string:
		prefix := used.take(value, left)
		if prefix == "" {
			return nil
		}
		m.Set("content", prefix)
	case []any:
		var kept []any
		for _, block := range value {
			text, ok := objStr(block, "text")
			if ok {
				prefix := used.take(text, left)
				if prefix != text {
					if prefix != "" {
						b := copyObject(block)
						b.Set("text", prefix)
						kept = append(kept, b)
					}
					break
				}
			} else {
				used.addContent([]any{block}, restore)
				if used.tokens() > left {
					break
				}
			}
			kept = append(kept, block)
		}
		if len(kept) == 0 {
			return nil
		}
		m.Set("content", kept)
	default:
		return nil
	}
	return m
}

func (p *promptText) take(text string, budget int) string {
	for i, r := range text {
		if unicode.Is(unicode.Han, r) {
			p.han++
		} else {
			p.other++
		}
		if p.tokens() > budget {
			return text[:i]
		}
	}
	return text
}
