package mistral

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"wb2api/internal/upstream/identity"
)

// Response is one decoded upstream answer. Mistral speaks plain OpenAI, so the
// body is not an envelope: Code stays nil unless the body carried an
// \"error.code\", which is the shape its 4xx errors use.
type Response struct {
	Status     int
	Code       *int
	CodeText   string
	Message    string
	Data       map[string]any
	Raw        map[string]any
	Bytes      []byte
	RetryAfter string
}

// OK reports an HTTP 2xx.
func (r *Response) OK() bool {
	return r != nil && r.Status >= 200 && r.Status <= 299
}

// Unauthorized reports the spellings Mistral uses for \"this key cannot serve\":
// a 401/403 for a dead or revoked key, a 402 for an exhausted budget.
func (r *Response) Unauthorized() bool {
	if r == nil {
		return false
	}
	switch r.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusPaymentRequired:
		return true
	}
	lowered := strings.ToLower(r.Message + " " + r.CodeText)
	return strings.Contains(lowered, "invalid api key") ||
		strings.Contains(lowered, "unauthorized") ||
		strings.Contains(lowered, "payment required") ||
		strings.Contains(lowered, "insufficient")
}

// authHeaders build the outbound header set. Mistral reads nothing but the
// bearer, but the plugin ships the same desktop-ish triple the other channels
// use so a middlebox cannot tell the clients apart at header granularity.
func authHeaders(token string) identity.Headers {
	h := identity.Headers{}
	h.Set("Authorization", "Bearer "+StripBearer(token))
	h.Set("Accept", "application/json")
	h.Set("Content-Type", "application/json")
	return h
}

// ChatHeaders is the header set of one chat attempt.
func ChatHeaders(token, requestID string) identity.Headers {
	h := authHeaders(token)
	h.Set("Accept", "text/event-stream, application/json, */*")
	if requestID == "" {
		requestID = RequestID()
	}
	h.Set("X-Request-Id", requestID)
	return h
}

// StripBearer removes a leading \"Bearer \" and stray whitespace/quotes from a
// pasted key: operators copy keys out of JSON dumps and browser panels.
func StripBearer(v string) string {
	s := strings.TrimSpace(v)
	s = strings.Trim(s, "\"'")
	if len(s) > 7 && strings.EqualFold(s[:7], "bearer ") {
		s = strings.TrimSpace(s[7:])
	}
	return s
}

// LooksLikeKey reports whether a string is plausibly a Mistral key. The panel
// and the importer use it to refuse rows that carry a WorkBuddy/raccoon JWT
// (three dot-separated segments) under the mistral realm.
func LooksLikeKey(v string) bool {
	s := StripBearer(v)
	if s == "" || strings.Count(s, ".") == 2 {
		return false
	}
	if strings.ContainsAny(s, " \t\r\n\"{},;") {
		return false
	}
	return len(s) >= 12
}

var requestSeq atomic.Uint64

// RequestID mints a per-attempt request id.
func RequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "wb-" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("wb-%d-%d", time.Now().UnixNano(), requestSeq.Add(1))
}

// Fingerprint is the stable, non-reversible identifier the pool uses in place
// of a uid for a key: the key itself must never appear in logs, cooldown maps
// or Redis keys.
func Fingerprint(key string) string {
	sum := sha256.Sum256([]byte(StripBearer(key)))
	return hex.EncodeToString(sum[:8])
}

// Do performs one request and decodes the body. A transport error is returned
// as-is; an HTTP error status is NOT an error -- callers classify the body.
func (c *Client) Do(ctx context.Context, method, url string, headers identity.Headers, body []byte) (*Response, error) {
	hc := c.http()
	req, err := http.NewRequestWithContext(ctx, method, url, bodyBytes(body))
	if err != nil {
		return nil, err
	}
	for _, h := range headers {
		req.Header.Set(h.Name, h.Value)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := readAllLimited(resp.Body, 8<<20)
	if err != nil {
		return nil, err
	}
	out := &Response{Status: resp.StatusCode, Bytes: raw, RetryAfter: resp.Header.Get("Retry-After")}
	obj := map[string]any{}
	if err := json.Unmarshal(raw, &obj); err == nil && obj != nil {
		out.Raw = obj
		out.Message = errorMessage(obj)
		out.CodeText = codeTextOf(obj)
		if code, ok := businessCode(obj); ok {
			out.Code = &code
		}
		if data, ok := obj["data"].(map[string]any); ok {
			out.Data = data
		} else {
			out.Data = obj
		}
	}
	if out.Message == "" && len(raw) > 0 && out.Raw == nil {
		out.Message = strings.TrimSpace(string(raw))
	}
	if out.Message == "" {
		out.Message = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return out, nil
}

func bodyBytes(b []byte) *strings.Reader {
	if b == nil {
		return strings.NewReader("")
	}
	return strings.NewReader(string(b))
}

// errorMessage reads Mistral's error shapes: {error:{message}}, {message} and
// {error: \"text\"}.
func errorMessage(body map[string]any) string {
	if e, ok := body["error"].(map[string]any); ok {
		if s, _ := e["message"].(string); strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	if s, _ := body["message"].(string); strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	if s, _ := body["error"].(string); strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	if s, _ := body["detail"].(string); strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	// FastAPI validation answers with a LIST under "detail": the confusing
	// "Extra inputs are not permitted" for a stray field, and the same shape
	// for a malformed part. Without this branch the message (and therefore the
	// classification) is lost and the request looks like a fatal 422 to the
	// caller.
	if list, ok := body["detail"].([]any); ok && len(list) > 0 {
		var parts []string
		for _, item := range list {
			entry, ok := item.(map[string]any)
			if !ok {
				continue
			}
			msg, _ := entry["msg"].(string)
			loc := ""
			if path, ok := entry["loc"].([]any); ok {
				for _, p := range path {
					switch v := p.(type) {
					case string:
						loc += "." + v
					case float64:
						loc += fmt.Sprintf(".%d", int(v))
					}
				}
			}
			parts = append(parts, strings.TrimSpace(fmt.Sprint(entry["type"], loc, ": ", msg)))
		}
		if len(parts) > 0 {
			return strings.Join(parts, "; ")
		}
	}
	return ""
}

// errorCode reads error.code as a number (Mistral's 4xx bodies) or as text.
func (r *Response) errorCode() int {
	if r == nil || r.Code == nil {
		return 0
	}
	return *r.Code
}
