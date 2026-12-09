package openai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"wb2api/internal/catalog"
	"wb2api/internal/jsonx"
	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream/custom"
)

func (h *Handler) customChannel(r string) (settings.CustomChannel, bool) {
	if h == nil || h.Settings == nil {
		return settings.CustomChannel{}, false
	}
	return h.Settings.CustomChannel(r)
}

func (h *Handler) customChatURL(rec *accounts.Record) string {
	if rec == nil {
		return ""
	}
	defBase := ""
	if ch, ok := h.customChannel(rec.Realm); ok {
		defBase = ch.DefaultBaseURL
	}
	return custom.ChatURL(custom.BaseURLOf(rec, defBase))
}

func (h *Handler) classifyCustom(q *request, acc *pool.Account, status int, body []byte,
	observed *accounts.Record, now time.Time) (result, bool) {
	if acc == nil || !realm.IsCustom(acc.Realm) {
		return result{}, false
	}
	redacted := string(redactBody(body, observed))
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		acc.MarkTokenBad(true)
		acc.NoteError("API Key 被上游拒绝", truncate(redacted, 200))
		q.demote(h, acc)
		h.logger().Warn("custom channel key rejected; parked",
			"realm", acc.Realm, "account", short(acc.UID), "status", status)
		return result{kind: retry, status: status, body: body}, true

	case http.StatusPaymentRequired:
		acc.NoteBalanceCooled("上游余额不足 (HTTP 402): "+truncate(redacted, 160), now)
		q.demote(h, acc)
		h.logger().Warn("custom channel account out of balance; cooled",
			"realm", acc.Realm, "account", short(acc.UID))
		return result{kind: retry, status: status, body: body}, true

	case http.StatusTooManyRequests:
		q.at.last429, q.at.last429Detail = true, truncate(redacted, 600)
		if rec, isNew := acc.NoteModelError(q.model, time.Time{}, 60*time.Second, "custom channel rate limited",
			truncate(redacted, 200), now); isNew && rec != nil {
			h.persistRecord(rec)
		}
		q.demote(h, acc)
		return result{kind: retry, status: status, body: body}, true

	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		// Client payload error: pass straight back instead of burning other keys.
		return result{kind: stop, status: status, body: body}, true
	}
	return result{}, false
}

// customModels returns the single shared model catalogue configured for one
// custom channel.
func (i *Info) customModels(rl string) ([]*jsonx.Obj, catalog.Meta) {
	meta := catalog.Meta{Source: "custom"}
	if i == nil || i.Chat == nil || i.Chat.Settings == nil {
		return nil, meta
	}
	ch, ok := i.Chat.Settings.CustomChannel(rl)
	if !ok || !ch.Enabled {
		return []*jsonx.Obj{}, meta
	}
	if ch.ModelsFetchedAt > 0 {
		meta.FetchedAt = float64(ch.ModelsFetchedAt)
	}
	models := append([]settings.CustomChannelModel(nil), ch.Models...)
	sort.Slice(models, func(a, b int) bool { return models[a].ID < models[b].ID })
	out := make([]*jsonx.Obj, 0, len(models))
	for _, m := range models {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		e := jsonx.NewObj()
		e.Set("id", id)
		e.Set("object", "model")
		e.Set("created", 0)
		owner := m.OwnedBy
		if owner == "" {
			owner = ch.ID
		}
		e.Set("owned_by", owner)
		out = append(out, e)
	}
	return out, meta
}

// customResponseBody adapts a custom channel response body so that both SSE
// streams ("data: ...") and plain non-streaming JSON chat.completion bodies
// ("{...}") are read uniformly by pipeStream, aggregate, messages, and
// responses sinks. SSE responses pass through with zero extra buffering.
func customResponseBody(q *request, body io.Reader) io.Reader {
	if body == nil || q == nil || !realm.IsCustom(q.realm) {
		return body
	}
	return &customStreamAdapter{src: body, openDesign: q.openDesign}
}

type customStreamAdapter struct {
	openDesign bool
	src        io.Reader
	active     io.Reader
}

func (a *customStreamAdapter) Read(p []byte) (int, error) {
	if a.active == nil {
		if err := a.init(); err != nil {
			return 0, err
		}
	}
	return a.active.Read(p)
}

func (a *customStreamAdapter) init() error {
	br := bufio.NewReaderSize(a.src, sseReadBlock)
	var prefix []byte
	var first byte
	for {
		b, err := br.ReadByte()
		if err != nil {
			if len(prefix) > 0 {
				a.active = bytes.NewReader(prefix)
				return nil
			}
			return err
		}
		prefix = append(prefix, b)
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			first = b
			break
		}
	}
	if first != '{' {
		a.active = io.MultiReader(bytes.NewReader(prefix), br)
		return nil
	}
	// Plain JSON body (non-streaming chat.completion or upstream JSON error).
	const maxJSONBody = 32 << 20
	rest, err := io.ReadAll(io.LimitReader(br, maxJSONBody))
	if err != nil {
		return err
	}
	raw := append(prefix, rest...)
	a.active = bytes.NewReader(jsonCompletionToSSE(raw, a.openDesign))
	return nil
}

// jsonCompletionToSSE translates one OpenAI non-streaming chat.completion JSON
// object into SSE frames ("data: ...\n\ndata: [DONE]\n\n"). Non-completion JSON
// objects (such as {"error": ...}) are wrapped as a single data frame so
// upstreamSSEError can surface them cleanly.
func jsonCompletionToSSE(raw []byte, openDesign bool) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil || doc == nil {
		var buf bytes.Buffer
		buf.WriteString("data: ")
		buf.Write(trimmed)
		buf.WriteString("\n\n")
		return buf.Bytes()
	}
	rawChoices, ok := doc["choices"].([]any)
	if !ok || len(rawChoices) == 0 {
		var buf bytes.Buffer
		buf.WriteString("data: ")
		buf.Write(trimmed)
		buf.WriteString("\n\n")
		return buf.Bytes()
	}
	outChoices := make([]any, 0, len(rawChoices))
	for i, item := range rawChoices {
		ch, ok := item.(map[string]any)
		if !ok {
			continue
		}
		delta := map[string]any{}
		if d, ok := ch["delta"].(map[string]any); ok {
			for k, v := range d {
				delta[k] = v
			}
		} else if msg, ok := ch["message"].(map[string]any); ok {
			if role, ok := msg["role"]; ok {
				delta["role"] = role
			}
			if content, exists := msg["content"]; exists && content != nil {
				switch cv := content.(type) {
				case string:
					delta["content"] = cv
				case []any:
					var textBuf, thinkBuf strings.Builder
					for _, part := range cv {
						pm, ok := part.(map[string]any)
						if !ok {
							continue
						}
						ptype, _ := pm["type"].(string)
						if ptype == "thinking" || ptype == "reasoning" {
							if s, _ := pm["thinking"].(string); s != "" {
								thinkBuf.WriteString(s)
							} else if s, _ := pm["text"].(string); s != "" {
								thinkBuf.WriteString(s)
							}
						} else if s, _ := pm["text"].(string); s != "" {
							textBuf.WriteString(s)
						}
					}
					if textBuf.Len() > 0 {
						delta["content"] = textBuf.String()
					}
					if thinkBuf.Len() > 0 {
						delta["reasoning_content"] = thinkBuf.String()
					}
				}
			}
			if rc, ok := msg["reasoning_content"].(string); ok && rc != "" {
				delta["reasoning_content"] = rc
			} else if r, ok := msg["reasoning"].(string); ok && r != "" {
				delta["reasoning_content"] = r
			}
			if openDesign && msg["reasoning_details"] != nil {
				delta["reasoning_details"] = msg["reasoning_details"]
			}
			if tcs, ok := msg["tool_calls"].([]any); ok && len(tcs) > 0 {
				normCalls := make([]any, 0, len(tcs))
				for idx, rawTC := range tcs {
					if tcm, ok := rawTC.(map[string]any); ok {
						cp := make(map[string]any, len(tcm)+1)
						for k, v := range tcm {
							cp[k] = v
						}
						if _, hasIdx := cp["index"]; !hasIdx {
							cp["index"] = idx
						}
						normCalls = append(normCalls, cp)
					}
				}
				if len(normCalls) > 0 {
					delta["tool_calls"] = normCalls
				}
			}
		}
		outChoice := map[string]any{
			"index": i,
			"delta": delta,
		}
		if idxVal, ok := ch["index"]; ok {
			outChoice["index"] = idxVal
		}
		if fr, ok := ch["finish_reason"]; ok {
			outChoice["finish_reason"] = fr
		}
		outChoices = append(outChoices, outChoice)
	}
	chunk := map[string]any{
		"object":  "chat.completion.chunk",
		"choices": outChoices,
	}
	if v, ok := doc["id"]; ok {
		chunk["id"] = v
	}
	if v, ok := doc["created"]; ok {
		chunk["created"] = v
	}
	if v, ok := doc["model"]; ok {
		chunk["model"] = v
	}
	if v, ok := doc["usage"]; ok && v != nil {
		chunk["usage"] = v
	}
	encoded, err := json.Marshal(chunk)
	if err != nil {
		var buf bytes.Buffer
		buf.WriteString("data: ")
		buf.Write(trimmed)
		buf.WriteString("\n\n")
		return buf.Bytes()
	}
	var buf bytes.Buffer
	buf.WriteString("data: ")
	buf.Write(encoded)
	buf.WriteString("\n\ndata: [DONE]\n\n")
	return buf.Bytes()
}
