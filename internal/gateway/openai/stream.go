package openai

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"wb2api/internal/gateway/leak"
	"wb2api/internal/gateway/ratelimit"
	"wb2api/internal/gateway/usageview"
	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/upstream/codearts"
)

const sseReadBlock = 64 << 10

// readLine returns the next line without copying when it fits the reader's
// buffer. The returned slice is only valid until the next call.
func readLine(br *bufio.Reader, acc *[]byte) ([]byte, error) {
	line, err := br.ReadSlice('\n')
	if err != bufio.ErrBufferFull {
		return line, err
	}
	*acc = append((*acc)[:0], line...)
	for err == bufio.ErrBufferFull {
		line, err = br.ReadSlice('\n')
		*acc = append(*acc, line...)
	}
	return *acc, err
}

// sseData extracts the payload of an SSE "data:" line; "" for comments,
// heartbeats and blank lines.
func sseData(line []byte) []byte {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] == ':' {
		return nil
	}
	for bytes.HasPrefix(line, []byte("data:")) {
		line = bytes.TrimSpace(line[5:])
	}
	if len(line) == 0 || line[0] == ':' {
		return nil
	}
	return line
}

// tokenEstimator mirrors the legacy estimate: CJK ideographs count one token
// each, everything else 3.6 characters per token. It is only used when the
// upstream reports no usage, and such numbers are flagged as estimates.
type tokenEstimator struct{ cjk, other int }

func (t *tokenEstimator) add(s string) {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			t.cjk++
		} else {
			t.other++
		}
	}
}

func (t *tokenEstimator) tokens() int {
	if t.cjk+t.other == 0 {
		return 0
	}
	o := int(float64(t.other) / 3.6)
	if o < 1 {
		o = 1
	}
	return t.cjk + o
}

type streamMeta struct {
	id      string
	model   string
	pin     string // client-visible model name; overrides the upstream id
	created int64
}

func (m *streamMeta) update(top rawObj) {
	if v, ok := top["id"]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil && s != "" {
			m.id = s
		}
	}
	if v, ok := top["model"]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil && s != "" {
			m.model = s
		}
	}
	// pin wins over the upstream id: a request that was served by a fallback
	// model still answers with the model the client asked for.
	if m.pin != "" {
		m.model = m.pin
	}
	if v, ok := top["created"]; ok {
		var n int64
		if json.Unmarshal(v, &n) == nil && n != 0 {
			m.created = n
		}
	}
}

type outChunk struct {
	ID      string      `json:"id"`
	Object  string      `json:"object"`
	Created int64       `json:"created"`
	Model   string      `json:"model"`
	Choices []outChoice `json:"choices"`
}

type outChoice struct {
	Index        int     `json:"index"`
	Delta        any     `json:"delta"`
	FinishReason *string `json:"finish_reason"`
}

func (m *streamMeta) chunk(delta any, finish *string) []byte {
	id := m.id
	if id == "" {
		id = "chatcmpl-wb"
	}
	created := m.created
	if created == 0 {
		created = time.Now().Unix()
	}
	b, _ := marshalNoEscape(outChunk{ID: id, Object: "chat.completion.chunk", Created: created, Model: m.model,
		Choices: []outChoice{{Index: 0, Delta: delta, FinishReason: finish}}})
	return b
}

func (m *streamMeta) usageChunk(usage json.RawMessage) []byte {
	b, _ := marshalNoEscape(map[string]any{
		"id": m.id, "object": "chat.completion.chunk", "created": m.created,
		"model": m.model, "choices": []any{}, "usage": usage,
	})
	return b
}

func (m *streamMeta) setChunkEnvelope(top rawObj, start time.Time) {
	if m.id == "" {
		m.id = "chatcmpl-wb"
	}
	if m.created == 0 {
		m.created = start.Unix()
	}
	top["id"], _ = json.Marshal(m.id)
	top["created"], _ = json.Marshal(m.created)
	top["model"], _ = json.Marshal(m.model)
	top["object"] = json.RawMessage(`"chat.completion.chunk"`)
}

type toolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func usageTotal(u json.RawMessage) int64 {
	var x struct {
		Total json.Number `json:"total_tokens"`
	}
	if json.Unmarshal(u, &x) != nil {
		return 0
	}
	n, _ := x.Total.Int64()
	return n
}

// pipeStream relays an upstream SSE stream to the client.
func (h *Handler) pipeStream(w http.ResponseWriter, r *http.Request, cancelUp func(), idleD time.Duration, body io.Reader,
	acc *pool.Account, model, keyID, effort string, start time.Time, maxTPS float64, names *codearts.ToolNameMap, shape *RequestShape, usageOpt ...bool) {
	isCodeArts := realm.IsCodeArts(acc.Realm)
	isMistral := realm.IsMistral(acc.Realm)
	// CodeArts and OpenDesign use the client's option to control a single
	// terminal usage frame. Other channels retain their upstream framing.
	isOpenDesign := !isCodeArts && len(usageOpt) > 0
	manageUsage := isCodeArts || isOpenDesign
	includeUsage := len(usageOpt) > 0 && usageOpt[0]
	removedPromptTokens := removedPromptTokensFrom(r.Context())

	hdr := w.Header()
	hdr.Set("Content-Type", "text/event-stream; charset=utf-8")
	hdr.Set("Cache-Control", "no-cache")
	hdr.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	bw := h.newRelayWriter(w, r)
	defer bw.Close()
	// Send headers under the same write bound as body frames. Keep any failure
	// sticky in the buffered writer so normal cancellation/accounting runs.
	_, _ = bw.WriteString("")
	headerErr := bw.Flush()
	if headerErr != nil {
		cancelUp()
	}
	stopBeat := startHeartbeat(bw, sseHeartbeat, cancelUp)
	defer stopBeat()
	flush := bw.Flush
	writeData := func(b []byte) error {
		if _, err := bw.WriteString("data: "); err != nil {
			return err
		}
		if _, err := bw.Write(b); err != nil {
			return err
		}
		if _, err := bw.WriteString("\n\n"); err != nil {
			return err
		}
		return bw.firstOutput(b)
	}
	writeChunk := func(b []byte) error {
		if !includeUsage {
			return writeData(b)
		}
		// The usage option requests one final usage-only chunk. Every ordinary
		// chunk has a null usage field under the Chat Completions contract.
		b = append(b[:len(b)-1], `,"usage":null}`...)
		return writeData(b)
	}

	if idleD <= 0 {
		idleD = 5 * time.Minute
	}
	holdMax := h.MaxHoldTime
	if holdMax <= 0 {
		holdMax = 20 * time.Second
	}
	var filter *leak.Filter
	if !isMistral {
		filter = leak.NewFilter(h.FilterMode)
	}
	pacer := newStreamPacer(maxTPS)
	var (
		br             *bufio.Reader
		acc2           []byte
		meta           = streamMeta{model: model, pin: model}
		pinnedModelRaw json.RawMessage
		est            tokenEstimator
		lastUsage      json.RawMessage
		pendingFin     string
		synthesized    bool
		emitted        bool
		sawContent     bool
		sawTools       bool
		sawReasoning   bool
		reasoningOnly  bool
		nChunks        int
		firstAt        time.Time
		lastAt         time.Time
		heldSince      time.Time
		heldTotal      time.Duration
		outcome        = "completed"
		status         = http.StatusOK
		streamErr      error
		clientClosed   = headerErr != nil
	)
	if meta.pin != "" {
		pinnedModelRaw = json.RawMessage(strconv.Quote(meta.pin))
	}
	br = bufio.NewReaderSize(&relayReader{body: body, idle: idleD, cancel: cancelUp, beforeRead: func() error {
		err := flush()
		if err != nil {
			clientClosed = true
		}
		return err
	}}, sseReadBlock)

	emitActions := func(acts []leak.Action) error {
		for _, a := range acts {
			switch a.Kind {
			case leak.Text:
				if a.Text == "" {
					continue
				}
				emitted = true
				if err := writeChunk(meta.chunk(map[string]string{"content": a.Text}, nil)); err != nil {
					return err
				}
			case leak.Calls:
				synthesized = true
				for i, c := range a.Calls {
					d := toolCallDelta{Index: i, ID: c.ID, Type: "function"}
					d.Function.Name, d.Function.Arguments = c.Name, c.Arguments
					emitted = true
					if err := writeChunk(meta.chunk(map[string]any{"tool_calls": []toolCallDelta{d}}, nil)); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	noteHeld := func(now time.Time) {
		if filter != nil && filter.Held() > 0 {
			if heldSince.IsZero() {
				heldSince = now
			}
		} else if !heldSince.IsZero() {
			heldTotal += now.Sub(heldSince)
			heldSince = time.Time{}
		}
	}

	noteSemantic := upstreamObserver(r.Context())
loop:
	for {
		line, err := readLine(br, &acc2)
		if len(line) > 0 {
			noteSemantic(line)
			now := time.Now()
			if data := sseData(line); data != nil && !bytes.Equal(data, []byte("[DONE]")) {
				if upstreamErr, isErr := upstreamSSEError(data); isErr {
					streamErr = upstreamErr
					break loop
				}
				if names != nil && !isCodeArts {
					// The client only knows the original tool names.
					if restored, changed := names.RestoreJSON(data); changed {
						data = restored
					}
				}
				nChunks++
				c, ok := parseChunk(data)
				if ok && isMistral {
					c.normalizeMistral()
				}
				if ok && pacer != nil {
					if n := c.outputTokens(); n > 0 {
						if perr := pacer.waitBefore(r.Context(), n, flush); perr != nil {
							clientClosed = true
							break loop
						}
					}
				}
				if firstAt.IsZero() {
					firstAt = now
				}
				lastAt = now
				if !ok {
					if werr := writeData(data); werr != nil {
						clientClosed = true
						break loop
					}
					emitted = true
				} else {
					if !isCodeArts || !emitted {
						meta.update(c.top)
					}
					if pinnedModelRaw != nil && c.top != nil {
						c.top["model"] = pinnedModelRaw
					}
					if u := c.usage(); u != nil && (lastUsage == nil || usageTotal(u) >= usageTotal(lastUsage)) {
						lastUsage = append(json.RawMessage(nil), u...)
					}
					if manageUsage {
						delete(c.top, "usage")
						meta.setChunkEnvelope(c.top, start)
					} else if u := c.usage(); u != nil && removedPromptTokens > 0 {
						c.top["usage"] = usageview.WithOriginalPrompt(u, removedPromptTokens)
					}
					for i := range c.deltas {
						if rs := c.reasoning(i); rs != "" {
							sawReasoning = true
							est.add(rs)
						}
						if c.toolCalls(i) {
							sawContent = true
							sawTools = true
						}
						piece := c.content(i)
						if piece != "" {
							sawContent = true
							est.add(piece)
							if filter != nil {
								acts := filter.Feed(piece)
								if len(acts) == 1 && acts[0].Kind == leak.Text && acts[0].Text == piece && filter.Held() == 0 {
									// Common case: nothing held back, forward the
									// upstream chunk as it is (keeps its id/created).
								} else {
									c.removeContent(i)
									if werr := emitActions(acts); werr != nil {
										clientClosed = true
										break loop
									}
								}
								noteHeld(now)
							}
						}
						if fr := c.holdFinish(i); fr != "" {
							pendingFin = fr
						}
					}
					if (!manageUsage || len(c.choices) > 0) && c.clean() {
						enc, eerr := c.encodeTracked()
						if eerr == nil {
							if werr := writeChunk(enc); werr != nil {
								clientClosed = true
								break loop
							}
							emitted = true
						}
					}
					if filter != nil && !heldSince.IsZero() && now.Sub(heldSince) > holdMax {
						if werr := emitActions(filter.ReleaseHeld()); werr != nil {
							clientClosed = true
							break loop
						}
						noteHeld(now)
					}
				}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				streamErr = err
			}
			break
		}
	}

	if !clientClosed {
		now := time.Now()
		if filter != nil {
			if werr := emitActions(filter.Flush()); werr != nil {
				clientClosed = true
			}
			noteHeld(now)
		}
		if isCodeArts && streamErr == nil {
			switch {
			case pendingFin == "", sawTools && pendingFin == "stop":
				pendingFin = "stop"
				if sawTools {
					pendingFin = "tool_calls"
				}
			}
		}
		reasoningOnly = streamErr == nil && !sawContent && sawReasoning && (!isCodeArts || pendingFin != "content_filter")
		if !clientClosed && streamErr == nil && (!isCodeArts || !reasoningOnly) && (synthesized || pendingFin != "") {
			reason := pendingFin
			if synthesized {
				reason = "tool_calls"
			}
			if werr := writeChunk(meta.chunk(map[string]string{}, &reason)); werr != nil {
				clientClosed = true
			} else if isCodeArts && reason == "content_filter" {
				emitted = true
			}
		}
		if !clientClosed && streamErr == nil && !emitted {
			errObj, _ := json.Marshal(map[string]apiError{"error": {Message: "empty upstream stream", Type: "server_error"}})
			_ = writeData(errObj)
		}
		if !clientClosed && reasoningOnly {
			// A reply that is nothing but thinking is not an answer: end the
			// stream as an error instead of a fake success with empty content.
			errObj, _ := json.Marshal(map[string]apiError{"error": {Message: reasoningOnlyMessage(pendingFin), Type: "server_error"}})
			if writeData(errObj) != nil {
				clientClosed = true
			}
		}
		if !clientClosed && r.Context().Err() == nil {
			if streamErr != nil {
				// Preserve buffered output, but never expose arbitrary upstream
				// error details (which may contain credentials or request data).
				h.noteStreamAccountFault(acc, streamRouteModel(r, model), streamErr)
				errObj, _ := json.Marshal(map[string]apiError{"error": {
					Message: h.streamErrorMessage(streamErr), Type: "server_error",
					RequestID: requestIDOf(r), UpstreamCode: streamFaultCode(streamErr),
				}})
				if writeData(errObj) != nil {
					clientClosed = true
				}
			} else if !reasoningOnly {
				if includeUsage && lastUsage != nil {
					usage := lastUsage
					if isCodeArts {
						usage = usageview.WithOriginalPrompt(usage, removedPromptTokens)
					}
					clientClosed = writeData(meta.usageChunk(usage)) != nil
				}
				if !clientClosed {
					_, err := bw.WriteString("data: [DONE]\n\n")
					clientClosed = err != nil
				}
			}
			if !clientClosed && flush() != nil {
				clientClosed = true
			}
		}
	}

	switch {
	case clientClosed || r.Context().Err() != nil:
		outcome = "client_aborted"
	case streamErr != nil:
		outcome = "upstream_aborted"
		status = http.StatusBadGateway
	case reasoningOnly:
		outcome = "failed"
		status = http.StatusBadGateway
	case pendingFin == "error":
		outcome = "failed"
		status = http.StatusBadGateway
	}

	ev := UsageEvent{At: start, Model: model, Account: acc.UID, KeyID: keyID, Stream: true,
		Outcome: outcome, Status: status, Elapsed: time.Since(start), HeldFor: heldTotal, Usage: lastUsage, Chunks: nChunks, Effort: effort,
		UpstreamCode: streamFaultCode(streamErr), UpstreamDiagnostic: codeArtsDiagnostic(streamErr, ""), RequestID: requestIDOf(r), Shape: shape}
	if !firstAt.IsZero() {
		ev.TTFT = firstAt.Sub(start)
		ev.Gen = lastAt.Sub(firstAt)
	}
	// For OpenDesign the terminal frame and ledger use the same provider
	// object, including when total_tokens is zero or absent.
	if (lastUsage == nil || (!isOpenDesign && usageTotal(lastUsage) == 0)) && est.tokens() > 0 {
		n := est.tokens()
		// Estimated numbers are flagged so pricing/limits can ignore them; the
		// prompt side is unknown and left at zero rather than invented.
		ev.Usage = json.RawMessage(`{"prompt_tokens":0,"completion_tokens":` + strconv.Itoa(n) + `,"total_tokens":` + strconv.Itoa(n) + `}`)
		ev.Estimated = true
	}
	h.emitWithLatency(r.Context(), ev)
}

type aggTool struct {
	index int
	id    string
	name  string
	args  bytes.Buffer
}

// collected is an upstream stream folded into one assistant message.
type collected struct {
	meta      streamMeta
	content   string
	reasoning string
	finish    string
	calls     []map[string]any
	usage     json.RawMessage
	estimated bool
	firstAt   time.Time
	lastAt    time.Time
	nChunks   int
	err       error // upstream read error (nil = clean end of stream)
}

// collect reads the whole upstream stream. With repair, tool calls the model
// printed as text are recovered into structured calls.
func (h *Handler) collect(r *http.Request, cancelUp func(), idleD time.Duration, body io.Reader, model string, repair bool) *collected {
	if idleD <= 0 {
		idleD = 5 * time.Minute
	}
	idle := time.AfterFunc(idleD, cancelUp)
	defer idle.Stop()

	br := bufio.NewReaderSize(body, sseReadBlock)
	var (
		acc2      []byte
		content   bytes.Buffer
		reasoning bytes.Buffer
		tools     = map[int]*aggTool{}
		est       tokenEstimator
		sawDone   bool
		res       = &collected{meta: streamMeta{model: model}, finish: "stop"}
	)
	noteSemantic := upstreamObserver(r.Context())
	for {
		line, err := readLine(br, &acc2)
		if len(line) > 0 {
			noteSemantic(line)
			idle.Reset(idleD)
			if data := sseData(line); data != nil && bytes.Equal(data, []byte("[DONE]")) {
				sawDone = true
			} else if data != nil {
				if upstreamErr, isErr := upstreamSSEError(data); isErr {
					res.err = upstreamErr
					break
				}
				now := time.Now()
				if res.firstAt.IsZero() {
					res.firstAt = now
				}
				res.lastAt = now
				res.nChunks++
				if c, ok := parseChunk(data); ok {
					// Normalize Mistral typed content arrays / message-only
					// frames inline so collect does not need an extra
					// mistralStreamBody wrapper pass.
					c.normalizeMistral()
					res.meta.update(c.top)
					if u := c.usage(); u != nil && (res.usage == nil || usageTotal(u) >= usageTotal(res.usage)) {
						res.usage = append(json.RawMessage(nil), u...)
					}
					for i := range c.deltas {
						if s := c.content(i); s != "" {
							content.WriteString(s)
							est.add(s)
						}
						if s := c.reasoning(i); s != "" {
							reasoning.WriteString(s)
							est.add(s)
						}
						if fr := c.finishReason(i); fr != "" {
							res.finish = fr
						}
						if c.deltas[i] != nil {
							if raw, ok := c.deltas[i]["tool_calls"]; ok {
								var tcs []struct {
									Index    *int   `json:"index"`
									ID       string `json:"id"`
									Function struct {
										Name      string `json:"name"`
										Arguments string `json:"arguments"`
									} `json:"function"`
								}
								if json.Unmarshal(raw, &tcs) == nil {
									for _, tc := range tcs {
										idx := len(tools)
										if tc.Index != nil {
											idx = *tc.Index
										}
										t := tools[idx]
										if t == nil {
											t = &aggTool{index: idx}
											tools[idx] = t
										}
										if tc.ID != "" {
											t.id = tc.ID
										}
										t.name += tc.Function.Name
										t.args.WriteString(tc.Function.Arguments)
									}
								}
							}
						}
					}
				}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				res.err = err
			}
			break
		}
	}
	if res.err == nil && r.Context().Err() != nil {
		res.err = r.Context().Err()
	}
	res.content, res.reasoning = content.String(), reasoning.String()
	idxs := make([]int, 0, len(tools))
	for i := range tools {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	// A stream cut off by max_tokens or a dropped connection leaves the last call
	// with half-written JSON: drop such calls instead of handing the client
	// unparsable arguments. Placeholders with no function name are dropped too.
	truncatedStream := res.finish == "length" || !sawDone
	for _, i := range idxs {
		t := tools[i]
		if t.name == "" {
			continue
		}
		if truncatedStream && truncatedArguments(t.args.String()) {
			continue
		}
		id := t.id
		if id == "" {
			id = newCallID()
		}
		res.calls = append(res.calls, map[string]any{"id": id, "type": "function",
			"function": map[string]any{"name": t.name, "arguments": t.args.String()}})
	}
	if repair && len(tools) == 0 {
		// a call the model printed instead of emitting arrives as content
		if rc, clean, ok := leak.RepairText(res.content); ok {
			res.content = clean
			for _, c := range rc {
				res.calls = append(res.calls, map[string]any{"id": c.ID, "type": "function",
					"function": map[string]any{"name": c.Name, "arguments": c.Arguments}})
			}
			res.finish = "tool_calls"
		}
	}
	switch {
	case len(res.calls) > 0:
		if res.finish == "stop" || res.finish == "" {
			res.finish = "tool_calls"
		}
	case res.finish == "tool_calls":
		// every call was a placeholder: end normally instead of leaving the
		// client waiting for a call that never comes
		res.finish = "stop"
	}
	if (res.usage == nil || usageTotal(res.usage) == 0) && est.tokens() > 0 {
		n := est.tokens()
		res.usage = json.RawMessage(`{"prompt_tokens":0,"completion_tokens":` + strconv.Itoa(n) + `,"total_tokens":` + strconv.Itoa(n) + `}`)
		res.estimated = true
	}
	return res
}

// usageEvent fills the common fields of the usage record of a collected stream.
func (c *collected) usageEvent(acc *pool.Account, model, keyID, effort string, start time.Time) UsageEvent {
	ev := UsageEvent{At: start, Model: model, Account: acc.UID, KeyID: keyID, Outcome: "completed", Status: http.StatusOK,
		Elapsed: time.Since(start), Usage: c.usage, Estimated: c.estimated, Chunks: c.nChunks, Effort: effort}
	if !c.firstAt.IsZero() {
		ev.TTFT, ev.Gen = c.firstAt.Sub(start), c.lastAt.Sub(c.firstAt)
	}
	return ev
}

// aggregate folds the upstream stream into one chat.completion response.
func (h *Handler) aggregate(w http.ResponseWriter, r *http.Request, cancelUp func(), idleD time.Duration, body io.Reader,
	acc *pool.Account, model, keyID, effort string, start time.Time, names *codearts.ToolNameMap) {

	res := h.collect(r, cancelUp, idleD, body, model, true)
	if realm.IsRaccoon(acc.Realm) {
		res.meta.model = model
	}
	if names != nil && !realm.IsCodeArts(acc.Realm) {
		for _, call := range res.calls {
			fn, ok := call["function"].(map[string]any)
			if !ok {
				continue
			}
			if name, ok := fn["name"].(string); ok {
				fn["name"] = names.RestoreName(name)
			}
		}
	}
	ev := res.usageEvent(acc, model, keyID, effort, start)
	if res.err != nil {
		markCollectedError(&ev, r)
		ev.UpstreamCode, ev.RequestID, ev.Shape = streamFaultCode(res.err), requestIDOf(r), requestShapeFrom(r.Context())
		ev.UpstreamDiagnostic = codeArtsDiagnostic(res.err, "")
		h.emitWithLatency(r.Context(), ev)
		h.noteStreamAccountFault(acc, streamRouteModel(r, model), res.err)
		if r.Context().Err() == nil {
			writeErrorFields(w, http.StatusBadGateway, h.streamErrorMessage(res.err), "server_error", ev.RequestID, ev.UpstreamCode)
		}
		return
	}
	if res.content == "" && res.reasoning != "" && len(res.calls) == 0 {
		ev.Outcome, ev.Status = "failed", http.StatusBadGateway
		h.emitWithLatency(r.Context(), ev)
		if r.Context().Err() == nil {
			writeError(w, http.StatusBadGateway, reasoningOnlyMessage(res.finish), "server_error")
		}
		return
	}
	msg := map[string]any{"role": "assistant", "content": res.content}
	if res.reasoning != "" {
		msg["reasoning_content"] = res.reasoning
	}
	if len(res.calls) > 0 {
		msg["tool_calls"] = res.calls
		if realm.IsCodeArts(acc.Realm) && res.content == "" {
			msg["content"] = nil
		}
	}
	id := res.meta.id
	if id == "" {
		id = "chatcmpl-wb"
	}
	created := res.meta.created
	if created == 0 {
		created = time.Now().Unix()
	}
	resp := map[string]any{
		"id": id, "object": "chat.completion", "created": created, "model": res.meta.model,
		"choices": []map[string]any{{"index": 0, "message": msg, "finish_reason": res.finish}},
	}
	if res.usage != nil {
		resp["usage"] = usageview.WithOriginalPrompt(res.usage, removedPromptTokensFrom(r.Context()))
	}
	b, err := marshalNoEscape(resp)
	if err != nil {
		ev.Outcome, ev.Status = "failed", http.StatusInternalServerError
		h.emitWithLatency(r.Context(), ev)
		writeError(w, http.StatusInternalServerError, "cannot encode response", "server_error")
		return
	}
	h.completeJSON(w, r, cancelUp, b, ev)
}

// truncatedArguments: a non-empty argument string that is not valid JSON.
func truncatedArguments(raw string) bool {
	t := strings.TrimSpace(raw)
	return t != "" && !json.Valid([]byte(t))
}

func newCallID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "call_" + hex.EncodeToString(b[:])
}

// streamErrorMessage returns the parsed upstream business error when there is
// one, and the deliberately vague default otherwise: raw bodies can carry
// credentials or request data.
func (h *Handler) streamErrorMessage(err error) string {
	if err == nil {
		return "upstream stream aborted"
	}
	if diagnostic := codeArtsDiagnostic(err, ""); diagnostic != "" {
		return diagnostic
	}
	msg := err.Error()
	if strings.Contains(msg, "InferHub.") || strings.Contains(msg, "TM.") || strings.Contains(msg, "APIG.") {
		return "upstream: " + msg
	}
	return "upstream stream aborted"
}

func codeArtsDiagnostic(err error, fallback string) string {
	var fault *codearts.ChatError
	if errors.As(err, &fault) && fault.Diagnostic != "" {
		return fault.Diagnostic
	}
	return fallback
}

func streamFaultCode(err error) string {
	var fault *codearts.ChatError
	if errors.As(err, &fault) {
		return fault.Code
	}
	return upstreamCodeOf([]byte(errText(err)))
}

func streamRouteModel(r *http.Request, fallback string) string {
	if meta := metaFrom(r.Context()); meta != nil && meta.codeArtsModel != "" {
		return meta.codeArtsModel
	}
	return fallback
}

// noteStreamAccountFault updates eligibility after a committed CodeArts reply.
// This path only affects future requests. The current turn is never replayed.
func (h *Handler) noteStreamAccountFault(acc *pool.Account, model string, err error) {
	if acc == nil || err == nil || !realm.IsCodeArts(acc.Realm) {
		return
	}
	var fault *codearts.ChatError
	if !errors.As(err, &fault) {
		return
	}
	now := time.Now()
	acc.NoteResult(false)
	code := fault.Code
	var wait time.Duration
	var until time.Time
	var reason string
	switch {
	case fault.Status == http.StatusPaymentRequired:
		acc.NoteBalanceCooled(fault.Error(), now)
		if rec := acc.MarkCreditsExhausted(now); rec != nil {
			h.persistRecord(rec)
		}
		return
	case codearts.IsModelAccessError(fault.Body):
		wait, reason = 30*time.Minute, "codearts model access"
	case fault.Status == http.StatusTooManyRequests:
		reset, hasReset := ratelimit.ParseReset(string(fault.Body))
		if ratelimit.IsAccountLevel(string(fault.Body), hasReset) {
			acc.NoteSoftRate(fault.Error(), now)
			return
		}
		wait, reason = time.Minute, "codearts model throttled"
		if hasReset {
			until = reset
			wait = max(time.Second, reset.Sub(now))
		}
	default:
		return
	}
	if rec, isNew := acc.NoteModelError(model, until, wait, reason, code, now); isNew && rec != nil {
		h.persistRecord(rec)
	}
}
