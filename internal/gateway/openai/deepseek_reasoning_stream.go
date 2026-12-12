package openai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"sort"
	"strings"

	"wb2api/internal/realm"
	"wb2api/internal/upstream/raccoon"
)

func deepSeekModel(model string) bool {
	return strings.HasPrefix(strings.TrimPrefix(raccoon.WireName(model), "sn-"), "deepseek-")
}

// deepSeekReasoningBody adapts the shared Chat Completions stream without
// imposing the CodeArts event, error or tool-name conventions on other realms.
func deepSeekReasoningBody(q *request, body io.Reader) io.Reader {
	if q == nil || realm.IsMistral(q.realm) || realm.IsGoogleAIPlan(q.realm) || (!deepSeekModel(q.model) && !q.openDesign) {
		return body
	}
	return &deepSeekReasoningStream{
		reader: bufio.NewReaderSize(body, sseReadBlock), observe: upstreamObserver(q.r.Context()),
		choices:    make(map[int]*codeArtsInlineReasoning),
		openDesign: q.openDesign, inline: deepSeekModel(q.model),
		arrays: ecoArrayStream{names: q.arrayTools},
	}
}

type deepSeekReasoningStream struct {
	arrays     ecoArrayStream
	openDesign bool
	inline     bool
	reader     *bufio.Reader
	observe    func([]byte)
	choices    map[int]*codeArtsInlineReasoning
	scratch    []byte
	frame      []byte
	readErr    error
}

func (s *deepSeekReasoningStream) Read(p []byte) (int, error) {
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
			// Deliver ready events without waiting for the next event on the
			// network. Batch complete buffered lines like the ordinary relay.
			buffered, _ := s.reader.Peek(s.reader.Buffered())
			if bytes.IndexByte(buffered, '\n') < 0 {
				break
			}
		}
		line, err := readLine(s.reader, &s.scratch)
		s.readErr = err
		if len(line) > 0 {
			s.observe(line)
			s.frame = s.rewrite(line)
		}
		if err == io.EOF && s.arrays.buffered > 0 {
			s.readErr = errEcoArrayArguments
		}
		if s.readErr == io.EOF && len(s.choices) > 0 {
			if tail := s.finishChoices(); len(tail) > 0 {
				if len(s.frame) > 0 && !bytes.HasSuffix(s.frame, []byte("\n")) {
					s.frame = append(s.frame, '\n')
				}
				s.frame = append(s.frame, tail...)
			}
		}
	}
	return n, nil
}

func (s *deepSeekReasoningStream) rewrite(line []byte) []byte {
	data := sseData(line)
	if bytes.Equal(data, []byte("[DONE]")) {
		if s.arrays.buffered > 0 {
			s.readErr = errEcoArrayArguments
			return nil
		}
		if tail := s.finishChoices(); len(tail) > 0 {
			return append(tail, line...)
		}
		return line
	}
	// Usage-only chunks, heartbeats and non-chat events stay byte-for-byte.
	if !bytes.Contains(data, []byte("\"choices\"")) {
		return line
	}
	c, ok := parseChunk(data)
	if !ok {
		return line
	}
	changed := false
	for i, choice := range c.choices {
		idx := i
		_ = json.Unmarshal(choice["index"], &idx)
		finish := c.finishReason(i) != ""
		if c.deltas[i] == nil && len(choice["message"]) > 0 {
			var message rawObj
			if json.Unmarshal(choice["message"], &message) == nil && message != nil {
				c.deltas[i] = message
				delete(choice, "message")
				changed, finish = true, true
			}
		}
		parser := s.choices[idx]
		toolChanged, err := s.arrays.rewrite(idx, c.deltas[i])
		if err != nil {
			s.readErr = err
			return nil
		}
		changed = changed || toolChanged
		if s.openDesign && normalizeOpenDesignReasoning(c.deltas[i]) {
			changed = true
		}
		if s.inline && parser == nil && c.deltas[i] != nil && len(c.deltas[i]["content"]) > 0 {
			parser = &codeArtsInlineReasoning{}
			s.choices[idx] = parser
		}
		if parser == nil {
			continue
		}
		if c.deltas[i] == nil {
			if !finish {
				continue
			}
			c.deltas[i] = rawObj{}
		}
		changed = parser.normalize(c.deltas[i], finish) || changed
		if finish {
			delete(s.choices, idx)
		}
	}
	if changed {
		// Suppress emptied choices independently so an ambiguous tag in one
		// choice cannot make the downstream cleaner discard its siblings.
		c.choices, c.deltas = nonEmptyReasoningChoices(c)
		if len(c.choices) == 0 {
			if c.usage() == nil {
				return nil
			}
			c.top["choices"] = json.RawMessage("[]")
		}
		if data, err := c.encode(); err == nil {
			return appendSSELine(nil, data)
		}
	}
	return line
}

// OpenDesign sends the same reasoning as both a string and typed details.
// Pick one representation; encrypted details are not displayable text.
func normalizeOpenDesignReasoning(delta rawObj) bool {
	if delta == nil || (delta["reasoning"] == nil && delta["reasoning_details"] == nil) {
		return false
	}
	if rawString(delta["reasoning_content"]) == "" {
		if rawString(delta["reasoning"]) != "" {
			delta["reasoning_content"] = delta["reasoning"]
		} else {
			var details []struct{ Type, Text, Summary string }
			_ = json.Unmarshal(delta["reasoning_details"], &details)
			var text strings.Builder
			for _, d := range details {
				switch d.Type {
				case "reasoning.text":
					text.WriteString(d.Text)
				case "reasoning.summary":
					text.WriteString(d.Summary)
				}
			}
			if text.Len() > 0 {
				delta["reasoning_content"], _ = json.Marshal(text.String())
			}
		}
	}
	delete(delta, "reasoning")
	delete(delta, "reasoning_details")
	return true
}

func nonEmptyReasoningChoices(c *chunk) ([]rawObj, []rawObj) {
	choices := c.choices[:0]
	deltas := c.deltas[:0]
	for i, choice := range c.choices {
		delta := c.deltas[i]
		if delta != nil && len(delta) == 0 && c.finishReason(i) == "" {
			continue
		}
		choices = append(choices, choice)
		deltas = append(deltas, delta)
	}
	return choices, deltas
}

func (s *deepSeekReasoningStream) finishChoices() []byte {
	var indexes []int
	for i := range s.choices {
		indexes = append(indexes, i)
	}
	sort.Ints(indexes)
	var frame []byte
	for _, i := range indexes {
		delta := rawObj{}
		if s.choices[i].normalize(delta, true) {
			data, _ := marshalNoEscape(map[string]any{"choices": []any{
				map[string]any{"index": i, "delta": delta, "finish_reason": nil},
			}})
			frame = appendSSELine(frame, data)
			frame = append(frame, '\n')
		}
	}
	clear(s.choices)
	return frame
}

func appendSSELine(out, data []byte) []byte {
	out = append(out, "data: "...)
	out = append(out, data...)
	return append(out, '\n')
}
