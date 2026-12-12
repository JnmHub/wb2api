package openai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"wb2api/internal/jsonx"
	"wb2api/internal/pool"
	"wb2api/internal/upstream/mistral"
	"wb2api/internal/upstream/mistralvibe"
)

// The plugin reports all four counts on message_delta (or the JSON message).
// Anthropic excludes cache hits and writes from input_tokens, OpenAI includes both.
type vibeEvent struct {
	Type  string `json:"type"`
	Usage *struct {
		Input  int64 `json:"input_tokens"`
		Output int64 `json:"output_tokens"`
		Read   int64 `json:"cache_read_input_tokens"`
		Write  int64 `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

func relayVibe(w http.ResponseWriter, body io.Reader, stream bool, ev *UsageEvent) error {
	complete := false
	observe := func(data []byte) {
		var event vibeEvent
		if json.Unmarshal(data, &event) != nil {
			return
		}
		switch event.Type {
		case "message_stop":
			complete = true
		case "message", "message_delta":
			complete = event.Type == "message"
			if u := event.Usage; u != nil {
				prompt := u.Input + u.Read + u.Write
				ev.Usage, _ = json.Marshal(map[string]any{"prompt_tokens": prompt, "completion_tokens": u.Output, "total_tokens": prompt + u.Output, "prompt_tokens_details": map[string]int64{"cached_tokens": u.Read}})
			}
		case "error":
			ev.Outcome = "failed"
		}
	}
	if !stream {
		data, err := io.ReadAll(body)
		if err != nil {
			return err
		}
		observe(data)
		if _, err = w.Write(data); err != nil {
			return err
		}
	} else {
		reader := bufio.NewReader(body)
		controller := http.NewResponseController(w)
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
					observe(data)
					ev.Chunks++
				}
				if _, writeErr := w.Write(line); writeErr != nil {
					return writeErr
				}
				if len(bytes.TrimSpace(line)) == 0 {
					_ = controller.Flush()
				}
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
		}
	}
	if !complete && ev.Outcome == "completed" {
		return io.ErrUnexpectedEOF
	}
	return nil
}

// Apply the same image budget before either protocol reaches the ACP bridge.
// Vibe strips provider prefixes before selecting its model.
func vibeBody(q *request) ([]byte, error) {
	model := q.model[strings.LastIndexByte(q.model, '/')+1:]
	messages, _ := q.payload.Arr("messages")
	trimmed, dropped, _ := mistral.TrimImagesCopy(messages, mistral.MaxRequestImages(model))
	if dropped == 0 && q.clientModel == "" && len(q.vibeMessages) != 0 {
		return q.vibeMessages, nil
	}
	payload := q.payload.Clone()
	payload.Set("model", q.model)
	if dropped > 0 {
		payload.Set("messages", trimmed)
	}
	return jsonx.Marshal(payload)
}

// Pass the original Messages document to the plugin after normal gateway admission.
func (h *Handler) vibeNative(q *request, acc *pool.Account) result {
	if acc.Proxy() != "" {
		return result{kind: stop, status: 503, body: publicRequestError("Mistral Vibe does not support account-specific proxies")}
	}
	b, err := vibeBody(q)
	if err != nil {
		return result{kind: prepareFailed, status: http.StatusBadRequest, prepareErr: err}
	}
	resp, err := mistralvibe.Call(q.r.Context(), "messages", acc.Record().AccessToken, b, q.r.Header)
	if err != nil {
		return result{kind: stop, status: 502, body: publicRequestError(err.Error())}
	}
	defer resp.Body.Close()
	if h.vibeRefused(q, acc, resp) {
		return result{kind: vibeLimit}
	}
	for _, k := range []string{"Content-Type", "Cache-Control", "Retry-After", "X-Should-Retry", "X-Magpie-Sign-In"} {
		if v := resp.Header.Get(k); v != "" {
			q.w.Header().Set(k, v)
		}
	}
	ev := UsageEvent{At: q.start, Model: q.model, Account: acc.UID, KeyID: q.keyID, Stream: q.stream, Status: resp.StatusCode, Outcome: "completed", RequestID: q.requestID}
	if resp.StatusCode != http.StatusOK {
		ev.Outcome = "failed"
	} else if q.sessionKey != "" {
		h.Pool.Affinity().BindObserved(q.sessionKey, acc.UID, q.affinityObservation)
	}
	q.w.WriteHeader(resp.StatusCode)
	err = relayVibe(q.w, resp.Body, q.stream && resp.StatusCode == http.StatusOK, &ev)
	if q.r.Context().Err() != nil {
		ev.Outcome = "client_aborted"
	} else if err != nil {
		ev.Outcome = "upstream_aborted"
	}
	if ev.Outcome == "completed" {
		acc.NoteResult(true)
		if lifted := acc.NoteSuccess(q.model); lifted != nil {
			h.persistRecord(lifted)
		}
	}
	ev.Elapsed = time.Since(q.start)
	h.emitWithLatency(q.r.Context(), ev)
	return result{kind: done}
}
