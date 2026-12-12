package googleai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
)

const maxReconnectsWithoutProgress = 3

// ContinueStream resumes an Interactions stream after a requires_continuation
// completion. next receives the provider's opaque continuation token.
func ContinueStream(body io.ReadCloser, next func(string) (io.ReadCloser, error)) io.ReadCloser {
	return &continuationStream{body: body, next: next, tools: make(map[int]bool)}
}

type continuationStream struct {
	body                   io.ReadCloser
	reader                 *bufio.Reader
	next                   func(string) (io.ReadCloser, error)
	token, resumed, status string
	reconnects             int
	tools                  map[int]bool
	content, terminal      bool
	mu                     sync.Mutex // Close may interrupt a read or a reconnect.
	pending                []byte
	closed                 bool
}

func (s *continuationStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(s.pending) > 0 {
		n := copy(p, s.pending)
		s.pending = s.pending[n:]
		return n, nil
	}
	for {
		s.mu.Lock()
		if s.closed || s.terminal {
			s.mu.Unlock()
			return 0, io.EOF
		}
		if s.reader == nil {
			s.reader = bufio.NewReaderSize(s.body, 64<<10)
		}
		s.mu.Unlock()
		frame, err := s.readFrame()
		if len(frame) > 0 {
			s.observe(frame)
		}
		if s.terminal && s.status == "requires_continuation" {
			if s.token == "" || s.token == s.resumed || s.content {
				return 0, errors.New("Google Interactions requested continuation without a fresh checkpoint")
			}
			if err := s.resume(); err != nil {
				return 0, err
			}
		} else if err != nil && !s.terminal {
			var network net.Error
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &network) && network.Timeout()) {
				return 0, err
			}
			// Never replay output or a partially delivered tool after an interruption.
			if s.token == "" || s.content || len(s.tools) != 0 || (s.status != "" && s.status != "in_progress" && s.status != "requires_continuation") || (s.status == "requires_continuation" && s.token == s.resumed) {
				if err == io.EOF {
					err = io.ErrUnexpectedEOF
				}
				return 0, err
			}
			if err := s.resume(); err != nil {
				return 0, err
			}
			if len(frame) == 0 {
				continue
			}
		}
		n := copy(p, frame)
		if n < len(frame) {
			s.pending = append(s.pending, frame[n:]...)
		}
		return n, nil
	}
}

func (s *continuationStream) resume() error {
	if s.next == nil {
		return errors.New("Google Interactions missing continuation handler")
	}
	if s.token == s.resumed {
		s.reconnects++
	} else {
		s.reconnects = 0
	}
	if s.reconnects > maxReconnectsWithoutProgress {
		return io.ErrUnexpectedEOF
	}
	s.mu.Lock()
	old := s.body
	s.body = nil
	s.mu.Unlock()
	if old == nil {
		return io.ErrClosedPipe
	}
	_ = old.Close()
	continued, err := s.next(s.token)
	if err != nil {
		return err
	}
	if continued == nil {
		return errors.New("Google Interactions continuation returned an empty stream")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		continued.Close()
		return io.ErrClosedPipe
	}
	s.body, s.reader = continued, nil
	s.resumed, s.status, s.terminal = s.token, "", false
	clear(s.tools)
	return nil
}

func (s *continuationStream) readFrame() ([]byte, error) {
	var frame []byte
	for {
		line, err := s.reader.ReadBytes('\n')
		frame = append(frame, line...)
		if len(line) > 0 && len(bytes.TrimSpace(line)) == 0 && len(frame) > 0 {
			return frame, nil
		}
		if err != nil {
			return frame, err
		}
	}
}

func (s *continuationStream) observe(frame []byte) {
	for _, line := range bytes.Split(frame, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(line[len("data:"):])
		var event rawInteractionsEvent
		if json.Unmarshal(payload, &event) != nil {
			s.content = true
			continue
		}
		switch event.EventType {
		case "interaction.status_update":
			s.status = event.Status
			if t := strings.TrimSpace(event.ContinuationToken); t != "" && t != s.token {
				s.token, s.content = t, false
			}
		case "interaction.completed":
			if event.Interaction == nil {
				s.content = true
				continue
			}
			s.terminal, s.status = true, event.Interaction.Status
			if t := strings.TrimSpace(event.Interaction.ContinuationToken); t != "" {
				s.token, s.content = t, false
			}
		case "step.start":
			if step := event.Step; step != nil {
				if step.Type == "function_call" {
					s.tools[event.Index] = true
				}
				if s.tools[event.Index] || len(step.Content) > 0 || len(step.Summary) > 0 || step.Signature != "" {
					s.content = true
				}
			}
		case "step.delta":
			s.content = true
		case "step.stop":
			if s.tools[event.Index] {
				delete(s.tools, event.Index)
				s.content = true
			}
		case "error":
			s.terminal = true
			s.status = "failed"
		}
	}
}

func (s *continuationStream) Close() error {
	s.mu.Lock()
	s.closed = true
	body := s.body
	s.body = nil
	s.mu.Unlock()
	if body != nil {
		return body.Close()
	}
	return nil
}
