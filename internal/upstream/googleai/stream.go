package googleai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"time"
)

// NewStreamAdapter translates Google Interactions API SSE events into standard
// OpenAI Chat Completions SSE chunks so pipeStream, aggregate, /v1/responses,
// /v1/messages, and Probe can consume them uniformly.
func NewStreamAdapter(src io.Reader, model string) io.Reader {
	if src == nil {
		return nil
	}
	return &streamAdapter{
		br:      bufio.NewReaderSize(src, 64<<10),
		closer:  readerCloser(src),
		model:   model,
		created: time.Now().Unix(),
		id:      "chatcmpl-gaip",
		steps:   map[int]*stepState{},
	}
}

type stepState struct {
	kind       string // "thought" | "model_output" | "function_call"
	toolIndex  int
	toolID     string
	toolName   string
	sawToolArg bool
}

type streamAdapter struct {
	br           *bufio.Reader
	closer       io.Closer
	model        string
	created      int64
	id           string
	steps        map[int]*stepState
	nextToolIdx  int
	hasToolCalls bool
	lastUsage    *rawInteractionsUsage
	buf          bytes.Buffer
	done         bool
	readErr      error
}

func (s *streamAdapter) Close() error {
	if s.closer != nil {
		return s.closer.Close()
	}
	return nil
}

func readerCloser(reader io.Reader) io.Closer {
	closer, _ := reader.(io.Closer)
	return closer
}

type rawInteractionsEvent struct {
	ContinuationToken string                `json:"continuation_token"`
	EventType         string                `json:"event_type"`
	Index             int                   `json:"index"`
	Step              *rawInteractionsStep  `json:"step"`
	Delta             *rawInteractionsDelta `json:"delta"`
	Interaction       *rawInteractionsBody  `json:"interaction"`
	InteractionID     string                `json:"interaction_id"`
	Status            string                `json:"status"`
	Usage             *rawInteractionsUsage `json:"usage"`
	Error             json.RawMessage       `json:"error"`
}

type rawInteractionsStep struct {
	Signature string                    `json:"signature"`
	Type      string                    `json:"type"`
	ID        string                    `json:"id"`
	Name      string                    `json:"name"`
	Arguments map[string]any            `json:"arguments"`
	Summary   []rawInteractionsTextPart `json:"summary"`
	Content   []rawInteractionsTextPart `json:"content"`
}

type rawInteractionsTextPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type rawInteractionsDelta struct {
	Type      string                   `json:"type"`
	Text      string                   `json:"text"`
	Arguments string                   `json:"arguments"`
	Content   *rawInteractionsTextPart `json:"content"`
}

type rawInteractionsBody struct {
	ID                string                `json:"id"`
	Status            string                `json:"status"`
	ContinuationToken string                `json:"continuation_token"`
	Usage             *rawInteractionsUsage `json:"usage"`
	Errors            []struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
}

type rawInteractionsUsage struct {
	TotalInputTokens   *int64 `json:"total_input_tokens"`
	TotalCachedTokens  *int64 `json:"total_cached_tokens"`
	TotalOutputTokens  *int64 `json:"total_output_tokens"`
	TotalThoughtTokens *int64 `json:"total_thought_tokens"`
	TotalTokens        *int64 `json:"total_tokens"`
}

func (s *streamAdapter) Read(p []byte) (int, error) {
	for s.buf.Len() == 0 {
		if s.done {
			if s.readErr != nil {
				return 0, s.readErr
			}
			return 0, io.EOF
		}
		if err := s.step(); err != nil {
			s.done = true
			if err != io.EOF {
				s.readErr = err
			}
			if s.buf.Len() == 0 {
				return 0, err
			}
			break
		}
	}
	return s.buf.Read(p)
}

func (s *streamAdapter) step() error {
	for {
		line, err := s.br.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 && bytes.HasPrefix(trimmed, []byte("data:")) {
				payload := bytes.TrimSpace(trimmed[5:])
				if len(payload) > 0 && !bytes.Equal(payload, []byte("[DONE]")) {
					s.handlePayload(payload)
					if s.buf.Len() > 0 {
						return nil
					}
				}
			}
		}
		if err != nil {
			return err
		}
	}
}

func (s *streamAdapter) handlePayload(payload []byte) {
	var ev rawInteractionsEvent
	if json.Unmarshal(payload, &ev) != nil {
		return
	}
	switch ev.EventType {
	case "interaction.created":
		if ev.Interaction != nil && ev.Interaction.ID != "" {
			s.id = ev.Interaction.ID
		}

	case "interaction.status_update":
		if ev.InteractionID != "" {
			s.id = ev.InteractionID
		}
		if ev.Usage != nil {
			s.lastUsage = ev.Usage
		}

	case "step.start":
		if ev.Step == nil {
			return
		}
		st := &stepState{kind: ev.Step.Type}
		switch ev.Step.Type {
		case "thought":
			s.steps[ev.Index] = st
			for _, part := range ev.Step.Summary {
				if part.Text != "" {
					s.emitDelta(map[string]any{"reasoning_content": part.Text}, nil)
				}
			}
		case "model_output":
			s.steps[ev.Index] = st
			for _, part := range ev.Step.Content {
				if part.Type == "text" && part.Text != "" {
					s.emitDelta(map[string]any{"content": part.Text}, nil)
				}
			}
		case "function_call":
			st.toolIndex = s.nextToolIdx
			s.nextToolIdx++
			st.toolID = ev.Step.ID
			st.toolName = ev.Step.Name
			s.hasToolCalls = true
			initArgs := ""
			if len(ev.Step.Arguments) > 0 {
				if b, err := json.Marshal(ev.Step.Arguments); err == nil {
					initArgs = string(b)
					st.sawToolArg = true
				}
			}
			s.steps[ev.Index] = st
			s.emitDelta(map[string]any{
				"tool_calls": []map[string]any{{
					"index": st.toolIndex,
					"id":    st.toolID,
					"type":  "function",
					"function": map[string]any{
						"name":      st.toolName,
						"arguments": initArgs,
					},
				}},
			}, nil)
		}

	case "step.delta":
		st := s.steps[ev.Index]
		if st == nil || ev.Delta == nil {
			return
		}
		switch ev.Delta.Type {
		case "text":
			if ev.Delta.Text != "" {
				s.emitDelta(map[string]any{"content": ev.Delta.Text}, nil)
			}
		case "thought_summary":
			if ev.Delta.Content != nil && ev.Delta.Content.Text != "" {
				s.emitDelta(map[string]any{"reasoning_content": ev.Delta.Content.Text}, nil)
			}
		case "arguments_delta":
			if st.kind == "function_call" && ev.Delta.Arguments != "" {
				st.sawToolArg = true
				s.emitDelta(map[string]any{
					"tool_calls": []map[string]any{{
						"index": st.toolIndex,
						"function": map[string]any{
							"arguments": ev.Delta.Arguments,
						},
					}},
				}, nil)
			}
		}

	case "step.stop":
		st := s.steps[ev.Index]
		if st != nil && st.kind == "function_call" && !st.sawToolArg {
			st.sawToolArg = true
			s.emitDelta(map[string]any{
				"tool_calls": []map[string]any{{
					"index": st.toolIndex,
					"function": map[string]any{
						"arguments": "{}",
					},
				}},
			}, nil)
		}

	case "error":
		msg := "Google Interactions stream error"
		var detail struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		}
		if json.Unmarshal(ev.Error, &detail) == nil && strings.TrimSpace(detail.Message) != "" {
			msg = strings.TrimSpace(detail.Message)
		}
		s.emitError(msg)
		s.done = true

	case "interaction.completed":
		if ev.Interaction == nil {
			return
		}
		if ev.Interaction.Status == "requires_continuation" {
			return
		}
		if ev.Interaction.ID != "" {
			s.id = ev.Interaction.ID
		}
		if ev.Interaction.Usage != nil {
			s.lastUsage = ev.Interaction.Usage
		}
		switch ev.Interaction.Status {
		case "failed", "cancelled":
			var msgs []string
			for _, e := range ev.Interaction.Errors {
				if m := strings.TrimSpace(e.Message); m != "" {
					msgs = append(msgs, m)
				}
			}
			msg := strings.Join(msgs, "\n")
			if msg == "" {
				msg = "Google Interactions " + ev.Interaction.Status
			}
			s.emitError(msg)
			s.done = true
			return
		}
		finish := "stop"
		if ev.Interaction.Status == "requires_action" || (ev.Interaction.Status == "completed" && s.hasToolCalls) {
			finish = "tool_calls"
		} else if ev.Interaction.Status == "incomplete" {
			finish = "length"
		}
		s.emitDelta(map[string]any{}, &finish)
		if u := mapInteractionsUsage(s.lastUsage); u != nil {
			s.emitUsage(u)
		}
		s.buf.WriteString("data: [DONE]\n\n")
		s.done = true
	}
}

func (s *streamAdapter) emitDelta(delta map[string]any, finish *string) {
	chunk := map[string]any{
		"id":      s.id,
		"object":  "chat.completion.chunk",
		"created": s.created,
		"model":   s.model,
		"choices": []map[string]any{{
			"index":         0,
			"delta":         delta,
			"finish_reason": finish,
		}},
	}
	s.writeJSONFrame(chunk)
}

func (s *streamAdapter) emitUsage(usage map[string]any) {
	chunk := map[string]any{
		"id":      s.id,
		"object":  "chat.completion.chunk",
		"created": s.created,
		"model":   s.model,
		"choices": []any{},
		"usage":   usage,
	}
	s.writeJSONFrame(chunk)
}

func (s *streamAdapter) emitError(message string) {
	frame := map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    "server_error",
		},
	}
	s.writeJSONFrame(frame)
}

func (s *streamAdapter) writeJSONFrame(v any) {
	var tmp bytes.Buffer
	enc := json.NewEncoder(&tmp)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return
	}
	b := bytes.TrimSuffix(tmp.Bytes(), []byte("\n"))
	s.buf.WriteString("data: ")
	s.buf.Write(b)
	s.buf.WriteString("\n\n")
}

func mapInteractionsUsage(u *rawInteractionsUsage) map[string]any {
	if u == nil {
		return nil
	}
	var prompt, cached, textOut, thought int64
	hasAny := false
	if u.TotalInputTokens != nil {
		prompt = *u.TotalInputTokens
		hasAny = true
	}
	if u.TotalCachedTokens != nil {
		cached = *u.TotalCachedTokens
		hasAny = true
	}
	if u.TotalOutputTokens != nil {
		textOut = *u.TotalOutputTokens
		hasAny = true
	}
	if u.TotalThoughtTokens != nil {
		thought = *u.TotalThoughtTokens
		hasAny = true
	}
	if !hasAny && u.TotalTokens == nil {
		return nil
	}
	completion := textOut + thought
	total := prompt + completion
	if u.TotalTokens != nil && *u.TotalTokens > 0 {
		total = *u.TotalTokens
	}
	out := map[string]any{
		"prompt_tokens":     prompt,
		"completion_tokens": completion,
		"total_tokens":      total,
	}
	if u.TotalCachedTokens != nil {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": cached}
	}
	if u.TotalThoughtTokens != nil {
		out["completion_tokens_details"] = map[string]any{"reasoning_tokens": thought}
	}
	return out
}
