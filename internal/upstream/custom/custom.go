// Package custom implements generic OpenAI-compatible custom channels where
// each account carries a Base URL and an API key.
package custom

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"wb2api/internal/jsonx"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/chathistory"
	"wb2api/internal/upstream/identity"
	"wb2api/internal/upstream/mistral"
)

const (
	// ExtraKey is the accounts.Record.Extra key holding custom channel metadata.
	ExtraKey = "custom"
	// DefaultTimeout bounds control-plane calls such as /v1/models discovery.
	DefaultTimeout = 30 * time.Second
)

var (
	// ErrKeyRejected indicates an upstream 401/403 credential failure.
	ErrKeyRejected = errors.New("custom channel API key rejected")
)

// Model is one entry discovered from GET /v1/models.
type Model struct {
	ID            string `json:"id"`
	Name          string `json:"name,omitempty"`
	OwnedBy       string `json:"owned_by,omitempty"`
	ContextWindow int64  `json:"context_length,omitempty"`
	InputBudget   int64  `json:"input_budget,omitempty"`
	MaxOutput     int64  `json:"max_output_tokens,omitempty"`
	Vision        bool   `json:"supports_vision,omitempty"`
}

// StripBearer trims whitespace, quotes, and any leading "Bearer " prefix.
func StripBearer(v string) string {
	s := strings.TrimSpace(v)
	s = strings.Trim(s, "\"'")
	if len(s) > 7 && strings.EqualFold(s[:7], "bearer ") {
		s = strings.TrimSpace(s[7:])
	}
	return s
}

// NormalizeBaseURL validates and trims a custom upstream base URL.
func NormalizeBaseURL(raw string) (string, error) {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	if s == "" {
		return "", errors.New("base URL is required")
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid base URL %q", raw)
	}
	return s, nil
}

// ChatURL resolves the chat completions endpoint from a base URL, avoiding
// duplicate /v1 segments when the operator already included /v1.
func ChatURL(baseURL string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if b == "" {
		return ""
	}
	low := strings.ToLower(b)
	switch {
	case strings.HasSuffix(low, "/chat/completions"):
		return b
	case strings.HasSuffix(low, "/v1"):
		return b + "/chat/completions"
	default:
		return b + "/v1/chat/completions"
	}
}

// ModelsURL resolves the /v1/models discovery endpoint from a base URL.
func ModelsURL(baseURL string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if b == "" {
		return ""
	}
	low := strings.ToLower(b)
	switch {
	case strings.HasSuffix(low, "/chat/completions"):
		return b[:len(b)-len("/chat/completions")] + "/models"
	case strings.HasSuffix(low, "/models"):
		return b
	case strings.HasSuffix(low, "/v1"):
		return b + "/models"
	default:
		return b + "/v1/models"
	}
}

// UID derives a deterministic account UID from (channelID, baseURL, key).
func UID(channelID, baseURL, key string) string {
	ch := strings.ToLower(strings.TrimSpace(channelID))
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	k := StripBearer(key)
	sum := sha256.Sum256([]byte(ch + "|" + b + "|" + k))
	return "cc-" + hex.EncodeToString(sum[:8])
}

// KeyLabel returns a masked display label for a key.
func KeyLabel(key string) string {
	k := StripBearer(key)
	if len(k) <= 8 {
		return "custom-key"
	}
	return k[:4] + "…" + k[len(k)-4:]
}

// BaseURLOf reads the base URL stored on a custom channel account, falling back
// to channelDefault when the record carries none.
func BaseURLOf(rec *accounts.Record, channelDefault string) string {
	if rec != nil {
		if m, ok := rec.Extra[ExtraKey].(map[string]any); ok {
			if s, _ := m["base_url"].(string); strings.TrimSpace(s) != "" {
				return strings.TrimRight(strings.TrimSpace(s), "/")
			}
		}
		dom := strings.TrimSpace(rec.Domain)
		if strings.HasPrefix(dom, "http://") || strings.HasPrefix(dom, "https://") {
			return strings.TrimRight(dom, "/")
		}
	}
	return strings.TrimRight(strings.TrimSpace(channelDefault), "/")
}

// KeyOf extracts the bearer API key from a custom channel account record.
func KeyOf(rec *accounts.Record) string {
	if rec == nil {
		return ""
	}
	return StripBearer(rec.AccessToken)
}

// WithBaseURL returns a shallow copy of rec with its custom base_url updated.
func WithBaseURL(rec *accounts.Record, baseURL string) *accounts.Record {
	if rec == nil {
		return nil
	}
	cp := *rec
	extra := map[string]any{}
	if rec.Extra != nil {
		maps.Copy(extra, rec.Extra)
	}
	sub := map[string]any{}
	if prev, ok := extra[ExtraKey].(map[string]any); ok {
		maps.Copy(sub, prev)
	}
	clean := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if clean == "" {
		delete(sub, "base_url")
		cp.Domain = ""
	} else {
		sub["base_url"] = clean
		cp.Domain = clean
	}
	extra[ExtraKey] = sub
	cp.Extra = extra
	return &cp
}

var requestSeq atomic.Uint64

// RequestID generates a per-attempt request identifier.
func RequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "wb-" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("wb-%d-%d", time.Now().UnixNano(), requestSeq.Add(1))
}

func applyHeaderOverrides(h *identity.Headers, overrides map[string]string) {
	if len(overrides) == 0 {
		return
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		name := strings.TrimSpace(k)
		if name == "" {
			continue
		}
		val := strings.TrimSpace(overrides[k])
		// Remove any existing header matching case-insensitively.
		filtered := (*h)[:0]
		for _, pair := range *h {
			if !strings.EqualFold(pair.Name, name) {
				filtered = append(filtered, pair)
			}
		}
		*h = filtered
		if val != "" {
			h.Set(name, val)
		}
	}
}

// ChatHeaders constructs outbound headers for a custom channel chat request,
// applying any channel-level header overrides.
func ChatHeaders(key, requestID string, overrides map[string]string) identity.Headers {
	h := identity.Headers{}
	if k := StripBearer(key); k != "" {
		h.Set("Authorization", "Bearer "+k)
	}
	h.Set("Accept", "text/event-stream, application/json, */*")
	h.Set("Content-Type", "application/json")
	if requestID == "" {
		requestID = RequestID()
	}
	h.Set("X-Request-Id", requestID)
	applyHeaderOverrides(&h, overrides)
	return h
}

// PrepareBody renders the outbound JSON body for a custom channel in a single
// serialization pass, optionally enforcing maxImages by trimming the oldest
// images in messages directly on the ordered jsonx tree.
func PrepareBody(payload *jsonx.Obj, model string, maxImages int) ([]byte, error) {
	body, _, err := PrepareLimited(payload, model, maxImages, chathistory.Limits{})
	return body, err
}

func PrepareLimited(payload *jsonx.Obj, model string, maxImages int, limits chathistory.Limits) ([]byte, int, error) {
	if payload == nil {
		return nil, 0, errors.New("empty request body")
	}
	out := payload.Clone()
	if m := strings.TrimSpace(model); m != "" {
		out.Set("model", m)
	}
	if maxImages > 0 {
		if msgs, ok := out.Get("messages").([]any); ok && len(msgs) > 0 {
			out.Set("messages", trimObjImages(msgs, maxImages))
		}
	}
	return limits.Marshal(out, nil)
}

// trimObjImages drops the oldest image parts exceeding limit across messages
// without round-tripping through map[string]any JSON decode/encode. It returns
// a shallow-copied messages slice when trimming occurs so the caller's payload
// is never mutated.
func trimObjImages(messages []any, limit int) []any {
	type slot struct{ msg, part int }
	var slots []slot
	for mi, raw := range messages {
		var content any
		switch m := raw.(type) {
		case *jsonx.Obj:
			content = m.Get("content")
		case map[string]any:
			content = m["content"]
		default:
			continue
		}
		parts, ok := content.([]any)
		if !ok {
			continue
		}
		for pi, item := range parts {
			var typ string
			hasURL := false
			switch p := item.(type) {
			case *jsonx.Obj:
				typ, _ = p.Get("type").(string)
				if typ == "image_url" {
					switch iu := p.Get("image_url").(type) {
					case *jsonx.Obj:
						if u, _ := iu.Get("url").(string); strings.TrimSpace(u) != "" {
							hasURL = true
						}
					case map[string]any:
						if u, _ := iu["url"].(string); strings.TrimSpace(u) != "" {
							hasURL = true
						}
					case string:
						hasURL = strings.TrimSpace(iu) != ""
					}
				}
			case map[string]any:
				typ, _ = p["type"].(string)
				if typ == "image_url" {
					hasURL = mistral.ImageURL(p) != ""
				}
			default:
				continue
			}
			if mistral.ImagePartTypes[typ] && (hasURL || typ != "image_url") {
				slots = append(slots, slot{mi, pi})
			}
		}
	}
	if len(slots) <= limit {
		return messages
	}
	dropCount := len(slots) - limit
	dropByMsg := make(map[int]map[int]bool)
	for i := 0; i < dropCount; i++ {
		s := slots[i]
		if dropByMsg[s.msg] == nil {
			dropByMsg[s.msg] = map[int]bool{}
		}
		dropByMsg[s.msg][s.part] = true
	}
	next := make([]any, len(messages))
	copy(next, messages)
	for mi, partSet := range dropByMsg {
		switch m := next[mi].(type) {
		case *jsonx.Obj:
			cloned := m.Clone()
			if parts, ok := cloned.Get("content").([]any); ok {
				cp := make([]any, len(parts))
				copy(cp, parts)
				for pi := range partSet {
					if pi < len(cp) {
						ph := jsonx.NewObj()
						ph.Set("type", "text")
						ph.Set("text", "[image omitted: request exceeded the model's per-request image limit]")
						cp[pi] = ph
					}
				}
				cloned.Set("content", cp)
			}
			next[mi] = cloned
		case map[string]any:
			cloned := make(map[string]any, len(m))
			maps.Copy(cloned, m)
			if parts, ok := cloned["content"].([]any); ok {
				cp := make([]any, len(parts))
				copy(cp, parts)
				for pi := range partSet {
					if pi < len(cp) {
						cp[pi] = map[string]any{"type": "text", "text": "[image omitted: request exceeded the model's per-request image limit]"}
					}
				}
				cloned["content"] = cp
			}
			next[mi] = cloned
		}
	}
	return next
}

// FetchModels queries GET <baseURL>/v1/models using key and optional header
// overrides, returning the parsed model list.
func FetchModels(ctx context.Context, cli *http.Client, baseURL, key string, overrides map[string]string) ([]Model, error) {
	endpoint := ModelsURL(baseURL)
	if endpoint == "" {
		return nil, errors.New("custom channel base URL is empty")
	}
	if cli == nil {
		cli = &http.Client{Timeout: DefaultTimeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	hdrs := identity.Headers{}
	if k := StripBearer(key); k != "" {
		hdrs.Set("Authorization", "Bearer "+k)
	}
	hdrs.Set("Accept", "application/json")
	applyHeaderOverrides(&hdrs, overrides)
	for _, pair := range hdrs {
		req.Header.Set(pair.Name, pair.Value)
	}
	resp, err := cli.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 %s 失败: %w", endpoint, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("读取模型响应失败: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%w (HTTP %d)", ErrKeyRejected, resp.StatusCode)
	}
	if resp.StatusCode/100 != 2 {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, fmt.Errorf("上游返回 HTTP %d: %s", resp.StatusCode, msg)
	}
	return ParseModelsBody(raw)
}

// ParseModelsBody decodes a standard OpenAI /v1/models JSON payload (or a bare
// model array).
func ParseModelsBody(raw []byte) ([]Model, error) {
	var rows []any
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil && obj != nil {
		if d, ok := obj["data"].([]any); ok {
			rows = d
		} else if d, ok := obj["models"].([]any); ok {
			rows = d
		}
	} else {
		var arr []any
		if err2 := json.Unmarshal(raw, &arr); err2 != nil {
			return nil, fmt.Errorf("模型目录 JSON 无效: %w", err)
		}
		rows = arr
	}
	seen := map[string]bool{}
	out := make([]Model, 0, len(rows))
	for _, item := range rows {
		var m Model
		switch t := item.(type) {
		case string:
			m.ID = strings.TrimSpace(t)
			m.Name = m.ID
		case map[string]any:
			m.ID = strings.TrimSpace(strVal(t["id"]))
			if m.ID == "" {
				m.ID = strings.TrimSpace(strVal(t["name"]))
			}
			m.Name = strings.TrimSpace(strVal(t["name"]))
			if m.Name == "" {
				m.Name = m.ID
			}
			m.OwnedBy = strings.TrimSpace(strVal(t["owned_by"]))
			if cw, ok := int64Val(t["context_length"]); ok && cw > 0 {
				m.ContextWindow = cw
			} else if cw, ok := int64Val(t["max_context_length"]); ok && cw > 0 {
				m.ContextWindow = cw
			}
			if mo, ok := int64Val(t["max_output_tokens"]); ok && mo > 0 {
				m.MaxOutput = mo
			} else if mo, ok := int64Val(t["max_tokens"]); ok && mo > 0 {
				m.MaxOutput = mo
			}
			if v, ok := t["supports_vision"].(bool); ok {
				m.Vision = v
			} else if caps, ok := t["capabilities"].(map[string]any); ok {
				if v, ok := caps["vision"].(bool); ok {
					m.Vision = v
				}
			}
			if meta, ok := t["metadata"].(map[string]any); ok {
				if m.ContextWindow == 0 {
					m.ContextWindow, _ = int64Val(meta["context_limit"])
				}
				m.InputBudget, _ = int64Val(meta["context_budget"])
				if m.MaxOutput == 0 {
					m.MaxOutput, _ = int64Val(meta["output_budget"])
				}
			}
			if arch, ok := t["architecture"].(map[string]any); ok {
				modalities, _ := arch["input_modalities"].([]any)
				for _, modality := range modalities {
					if modality == "image" {
						m.Vision = true
					}
				}
			}
		default:
			continue
		}
		if m.ID == "" {
			continue
		}
		low := strings.ToLower(m.ID)
		if seen[low] {
			continue
		}
		seen[low] = true
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func strVal(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func int64Val(v any) (int64, bool) {
	switch t := v.(type) {
	case float64:
		return int64(t), true
	case int64:
		return t, true
	case int:
		return int64(t), true
	case json.Number:
		i, err := t.Int64()
		return i, err == nil
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		return i, err == nil
	}
	return 0, false
}
