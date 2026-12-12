package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"wb2api/internal/gateway/anthropic"
	"wb2api/internal/gateway/usageview"
	"wb2api/internal/jsonx"
	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/upstream/mistralvibe"
)

func writeAnthropicError(w http.ResponseWriter, status int, msg string) {
	writeAnthropicCodedError(w, status, msg, "")
}

func writeAnthropicCodedError(w http.ResponseWriter, status int, msg, code string) {
	doc := anthropic.ErrorObj(status, msg, "")
	if code != "" {
		detail, _ := doc.Obj("error")
		detail.Set("code", code)
	}
	b, _ := jsonx.Marshal(doc)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

func writeAnthropicRateLimited(w http.ResponseWriter, wait int, message, detail string) {
	if wait < 1 {
		wait = 60
	}
	text := message
	if text == "" {
		text = fmt.Sprintf("upstream rate limit reached for this model; retry in %ds", wait)
		if detail != "" {
			text += " - " + truncate(detail, 200)
		}
	}
	b, _ := jsonx.Marshal(anthropic.ErrorObj(429, text, "rate_limit_error"))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Retry-After", fmt.Sprint(wait))
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write(append(b, '\n'))
}

// Messages serves the Anthropic Messages API (/v1/messages and
// /v1/messages/count_tokens) on top of the chat pipeline. It is off by default
// (the gateway ignores cache_control, which can cost extra credits): enable it
// with the enable_anthropic_messages setting or WB_ENABLE_ANTHROPIC_MESSAGES=1.
type Messages struct {
	Chat *Handler
}

func (m *Messages) enabled() bool {
	if m.Chat.Settings.AnthropicMessages() {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WB_ENABLE_ANTHROPIC_MESSAGES"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func (m *Messages) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := m.Chat
	// Same probe tolerance as Chat Completions: a preflight or reachability
	// check must not read as "endpoint broken".
	if r.Method == http.MethodOptions {
		w.Header().Set("Allow", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-API-Key, Anthropic-Version")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		writeAnthropicError(w, http.StatusMethodNotAllowed,
			"method "+r.Method+" is not allowed on "+r.URL.Path+": this endpoint only accepts POST")
		return
	}
	start := time.Now()
	key, ok := h.authenticate(r)
	if !ok {
		writeAnthropicError(w, http.StatusUnauthorized, "missing or invalid API key")
		return
	}
	// fail closed until the Anthropic-to-Chat bridge has verified prompt-cache
	// parity: reject before forwarding or recording any paid usage
	vibe := h.targetRealm(r, key) == realm.MistralVibe
	if !vibe && !m.enabled() {
		writeAnthropicError(w, http.StatusBadRequest, "Anthropic Messages is disabled by default: this gateway "+
			"translates requests to Chat Completions and ignores cache_control. This can cause excessive credit "+
			"consumption. Enable it in the Settings panel or set WB_ENABLE_ANTHROPIC_MESSAGES=1 to opt in at your own risk.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, h.maxBody())
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeAnthropicError(w, http.StatusRequestEntityTooLarge, "payload too large")
			return
		}
		writeAnthropicError(w, http.StatusBadRequest, "cannot read request body")
		return
	}
	payload, err := jsonx.UnmarshalObj(body)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "request body must be a JSON object")
		return
	}
	if vibe {
		if strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/count_tokens") {
			resp, err := mistralvibe.Call(r.Context(), "count_tokens", "", body, nil)
			if err != nil {
				writeAnthropicError(w, 502, err.Error())
				return
			}
			defer resp.Body.Close()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
			return
		}
		h.run(w, r, start, key, payload, runOpts{anthropic: true, rawBody: body, sessionKey: extractSessionKey(r, payload)})
		return
	}
	if err := h.openDesignAttachments(r, key, payload, "messages"); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, err.Error())
		return
	}
	opt := anthropic.Options{}
	if h.Catalog != nil {
		opt.MaxOutputTokens = h.Catalog.MaxOutputTokens
	}
	chat, err := anthropic.ToChat(payload, opt)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/count_tokens") {
		b, _ := jsonx.Marshal(jsonObj("input_tokens", anthropic.EstimateChatTokens(chat)))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(append(b, '\n'))
		return
	}
	wantStream := jsonx.Truthy(chat.Get("stream"))
	h.run(w, r, start, key, chat, runOpts{forceStream: true, stream: wantStream, anthropic: true,
		sessionKey: extractSessionKey(r, chat), sink: h.messagesSink(wantStream), rawBody: body})
}

func (h *Handler) messagesSink(wantStream bool) sinkFunc {
	return func(q *request, acc *pool.Account, cancel context.CancelFunc, idle time.Duration, body io.Reader) {
		if wantStream {
			h.messagesStream(q, acc, cancel, idle, body, q.viewModel())
		} else {
			h.messagesWhole(q, acc, cancel, idle, body, q.viewModel())
		}
	}
}

func jsonObj(k string, n int) *jsonx.Obj {
	o := jsonx.NewObj()
	o.Set(k, json.Number(strconv.Itoa(n)))
	return o
}

func (h *Handler) messagesWhole(q *request, acc *pool.Account, cancel context.CancelFunc, idle time.Duration, body io.Reader, model string) {
	res := h.collect(q.r, cancel, idle, body, model, true)
	if realm.IsRaccoon(acc.Realm) {
		res.meta.model = model
	}
	ev := res.usageEvent(acc, model, q.keyID, q.effort(h), q.start)
	if res.err != nil {
		markCollectedError(&ev, q.r)
		ev.UpstreamCode, ev.RequestID, ev.Shape = streamFaultCode(res.err), q.requestID, q.shape
		ev.UpstreamDiagnostic = codeArtsDiagnostic(res.err, "")
		h.noteStreamAccountFault(acc, q.model, res.err)
		h.emitWithLatency(q.r.Context(), ev)
		if q.r.Context().Err() == nil {
			writeAnthropicError(q.w, http.StatusBadGateway, codeArtsDiagnostic(res.err, "upstream stream aborted"))
		}
		return
	}
	chat := chatFromCollected(res, removedPromptTokensFrom(q.r.Context()))
	out := anthropic.ChatToMessages(chat, anthropic.Env{}, anthropic.DefaultCached)
	b, err := jsonx.Marshal(out)
	if err != nil {
		writeAnthropicError(q.w, http.StatusInternalServerError, "cannot encode response")
		return
	}
	h.completeJSON(q.w, q.r, cancel, b, ev)
}

// chatFromCollected rebuilds a chat.completion object from a folded stream.
func chatFromCollected(res *collected, removedPromptTokens int) *jsonx.Obj {
	msg := jsonx.NewObj()
	msg.Set("role", "assistant")
	msg.Set("content", res.content)
	if res.reasoning != "" {
		msg.Set("reasoning_content", res.reasoning)
	}
	if len(res.calls) > 0 {
		var calls []any
		for _, c := range res.calls {
			fn := c["function"].(map[string]any)
			f := jsonx.NewObj()
			f.Set("name", fn["name"])
			f.Set("arguments", fn["arguments"])
			tc := jsonx.NewObj()
			tc.Set("id", c["id"])
			tc.Set("type", "function")
			tc.Set("function", f)
			calls = append(calls, tc)
		}
		msg.Set("tool_calls", calls)
	}
	choice := jsonx.NewObj()
	choice.Set("index", json.Number("0"))
	choice.Set("message", msg)
	choice.Set("finish_reason", res.finish)
	chat := jsonx.NewObj()
	chat.Set("id", res.meta.id)
	chat.Set("model", res.meta.model)
	chat.Set("choices", []any{choice})
	if res.usage != nil {
		if u, err := jsonx.UnmarshalObj(usageview.WithOriginalPrompt(res.usage, removedPromptTokens)); err == nil {
			chat.Set("usage", u)
		}
	}
	return chat
}

func (h *Handler) messagesStream(q *request, acc *pool.Account, cancelUp context.CancelFunc, idleD time.Duration, body io.Reader, model string) {
	w := q.w
	hdr := w.Header()
	hdr.Set("Content-Type", "text/event-stream; charset=utf-8")
	hdr.Set("Cache-Control", "no-cache")
	hdr.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	bw := h.newRelayWriter(w, q.r)
	stopBeat := startHeartbeat(bw, sseHeartbeat, func() { cancelUp() })
	defer stopBeat()
	defer bw.Close()
	flush := bw.Flush
	if idleD <= 0 {
		idleD = 5 * time.Minute
	}
	s := anthropic.NewStream(model, anthropic.Env{}, anthropic.DefaultCached)
	pacer := newStreamPacer(q.maxTPS)
	var (
		acc2          []byte
		firstAt       time.Time
		lastAt        time.Time
		nChunks       int
		streamErr     error
		clientClosed  bool
		sawContent    bool
		sawReasoning  bool
		reasoningOnly bool
	)
	br := bufio.NewReaderSize(&relayReader{body: body, idle: idleD, cancel: cancelUp, beforeRead: func() error {
		err := flush()
		if err != nil {
			clientClosed = true
		}
		return err
	}}, sseReadBlock)
	noteSemantic := upstreamObserver(q.r.Context())
	for !clientClosed {
		line, err := readLine(br, &acc2)
		if len(line) > 0 {
			noteSemantic(line)
			if data := sseData(line); data != nil && !bytes.Equal(data, []byte("[DONE]")) {
				if pacer != nil {
					if n := chunkOutputTokens(data); n > 0 {
						if perr := pacer.waitBefore(q.r.Context(), n, flush); perr != nil {
							clientClosed = true
							break
						}
					}
				}
				now := time.Now()
				if firstAt.IsZero() {
					firstAt = now
				}
				lastAt = now
				nChunks++
				if ct, rs, cl := chunkSignals(data); ct || cl {
					sawContent = true
					_ = rs
				} else if rs {
					sawReasoning = true
				}
			}
			for _, f := range s.Line(line) {
				if _, werr := bw.Write(f); werr != nil {
					clientClosed = true
					break
				}
				if bw.firstOutput(f) != nil {
					clientClosed = true
					break
				}
			}
			if s.Failed() {
				// An error is terminal even when upstream leaves its socket open.
				// Preserve the converter's failed outcome and buffered error frame.
				cancelUp()
				break
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				streamErr = err
			}
			break
		}
	}
	switch {
	case clientClosed:
	case streamErr != nil:
		h.noteStreamAccountFault(acc, q.model, streamErr)
		_, _ = bw.Write(anthropic.ErrorFrame("api_error", codeArtsDiagnostic(streamErr, "upstream stream aborted")))
	case !sawContent && sawReasoning:
		// Thinking without an answer is a failure, not a blank success.
		reasoningOnly = true
		_, _ = bw.Write(anthropic.ErrorFrame("api_error", reasoningOnlyDetail))
	default:
		for _, f := range s.FinishWithOriginalPrompt(removedPromptTokensFrom(q.r.Context())) {
			_, _ = bw.Write(f)
		}
	}
	if !clientClosed {
		_ = flush()
	}
	outcome, status := "completed", http.StatusOK
	switch {
	case clientClosed || q.r.Context().Err() != nil:
		outcome = "client_aborted"
	case streamErr != nil:
		outcome, status = "upstream_aborted", http.StatusBadGateway
	case reasoningOnly:
		outcome, status = "failed", http.StatusBadGateway
	case s.Failed():
		outcome, status = "failed", http.StatusBadGateway
	}
	ev := UsageEvent{At: q.start, Model: model, Account: acc.UID, KeyID: q.keyID, Stream: true, Outcome: outcome,
		Status: status, Elapsed: time.Since(q.start), Usage: usageJSON(s.Usage()), Chunks: nChunks, Effort: q.effort(h),
		UpstreamCode: streamFaultCode(streamErr), UpstreamDiagnostic: codeArtsDiagnostic(streamErr, ""), RequestID: q.requestID, Shape: q.shape}
	if !firstAt.IsZero() {
		ev.TTFT, ev.Gen = firstAt.Sub(q.start), lastAt.Sub(firstAt)
	}
	h.emitWithLatency(q.r.Context(), ev)
}
