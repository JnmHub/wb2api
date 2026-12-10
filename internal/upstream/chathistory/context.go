package chathistory

import (
	"errors"
	"unicode/utf8"

	"wb2api/internal/jsonx"
)

// FitMessages enforces a channel-specific budget after tools, output and
// protocol overhead have been reserved. Drop complete old turns first; only
// shorten user/tool text if the protected current turn alone will not fit.
func FitMessages(out *jsonx.Obj, budget int, cost func(any) (int, error)) (int, error) {
	msgs, _ := out.Arr("messages")
	if len(msgs) == 0 {
		return 0, errors.New("at least one message is required")
	}
	sizes := make([]int, len(msgs))
	used := 0
	for i, msg := range msgs {
		n, err := cost(msg)
		if err != nil {
			return 0, err
		}
		sizes[i] = n
		used += n
	}
	if used <= budget {
		return 0, nil
	}
	turns, crossing := historyBoundaries(msgs, nil)
	cut, cursor, droppable := 0, 0, 0
	for _, boundary := range turns {
		for ; cursor < boundary; cursor++ {
			role, _ := objStr(msgs[cursor], "role")
			if role != "system" && role != "developer" {
				droppable += sizes[cursor]
			}
		}
		if crossing[boundary] == 0 {
			cut = boundary
			if used-droppable <= budget {
				break
			}
		}
	}
	removed := 0
	kept := make([]any, 0, len(msgs))
	for i, msg := range msgs {
		role, _ := objStr(msg, "role")
		if i < cut && role != "system" && role != "developer" {
			used -= sizes[i]
			removed += messageTokens(msg, nil)
			continue
		}
		kept = append(kept, msg)
	}
	// Shorten tool output before user text. Never slice tool-call JSON, IDs,
	// schemas, system instructions or media payloads to manufacture a fit.
	for _, role := range []string{"tool", "function", "user"} {
		for i, msg := range kept {
			if used <= budget {
				break
			}
			if r, _ := objStr(msg, "role"); r != role {
				continue
			}
			m := copyObject(msg)
			if m == nil {
				continue
			}
			old, err := cost(m)
			if err != nil {
				return 0, err
			}
			content := m.Get("content")
			n := old
			// The budget may be in estimated tokens. Removing one byte per
			// excess unit need not suffice; measure again before accepting.
			cutBytes := used - budget
			for {
				m.Set("content", shortenContent(content, cutBytes))
				n, err = cost(m)
				if err != nil {
					return 0, err
				}
				if used-old+n <= budget || old == n || cutBytes >= 2*old {
					break
				}
				cutBytes += max(used-old+n-budget, cutBytes/2)
			}
			used -= old - n
			removed += messageTokens(msg, nil) - messageTokens(m, nil)
			kept[i] = m
		}
	}
	if used > budget {
		return 0, errors.New("context budget too small for protected instructions, tools and current turn")
	}
	out.Set("messages", kept)
	return removed, nil
}

func shortenContent(content any, excess int) any {
	switch c := content.(type) {
	case string:
		return shortenText(c, excess)
	case []any:
		parts := append([]any(nil), c...)
		for i, block := range c {
			if excess <= 0 {
				break
			}
			if typ, _ := objStr(block, "type"); typ != "text" {
				continue
			}
			s, _ := objStr(block, "text")
			part := copyObject(block)
			short := shortenText(s, excess)
			part.Set("text", short)
			parts[i] = part
			excess -= len(s) - len(short)
		}
		return parts
	}
	return content
}

func shortenText(s string, excess int) string {
	const marker = "[truncated]"
	end := len(s) - excess - len(marker)
	if end <= 0 {
		if len(s) <= len(marker) {
			return s
		}
		return marker
	}
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + marker
}
