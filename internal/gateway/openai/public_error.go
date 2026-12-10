package openai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"wb2api/internal/gateway/ratelimit"
)

var odSafeField = regexp.MustCompile(`^(?:model|logprobs|top_logprobs|n|response_format(?:\.type)?|max_tokens|temperature|top_p|tool_choice|messages\[[0-9]{1,6}\]\.(?:role|content(?:\[[0-9]{1,6}\]\.(?:type|text|image_url))?|tool_call_id)|tools\[[0-9]{1,6}\]\.function\.(?:name|parameters))$`)
var odRequestID = regexp.MustCompile(`^(?:[0-9a-fA-F]{32}|[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12})$`)
var odVendorCode = regexp.MustCompile(`^(?:[0-9]{1,12}|(?:InferHub|TM|APIG)\.[0-9.]{1,32}|invalid_request_error|invalid_parameter|unsupported_parameter|context_length_exceeded)$`)

func openDesignErrorFields(body []byte) (code, diagnostic string) {
	var doc struct {
		Error struct {
			Param string
			Code  json.RawMessage
		}
		Code json.RawMessage `json:"error_code"`
		ID   string          `json:"request_id"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return "", ""
	}
	for _, raw := range []json.RawMessage{doc.Error.Code, doc.Code} {
		candidate := string(raw)
		if len(raw) > 0 && raw[0] == '"' {
			_ = json.Unmarshal(raw, &candidate)
		}
		if odVendorCode.MatchString(candidate) {
			code = candidate
			break
		}
	}
	var fields []string
	if odSafeField.MatchString(doc.Error.Param) {
		fields = append(fields, "field: "+doc.Error.Param)
	}
	if odRequestID.MatchString(doc.ID) {
		fields = append(fields, "upstream request_id: "+doc.ID)
	}
	return code, strings.Join(fields, "; ")
}

// publicUpstreamDetail classifies untrusted upstream diagnostics into fixed
// public phrases. Redacting known token patterns is not sufficient: a server
// can echo arbitrary prompts, credentials, proxy URLs or private addresses.
// Scheduling still sees the original body; only the client-facing copy changes.
func publicUpstreamDetail(status int, body []byte) string {
	text := truncate(string(body), 4096)
	code := modelScopedErrorCode([]byte(text))
	known := map[int]string{
		11102: "model service not found",
		11128: "content rejected by upstream policy",
		11129: "invalid function parameters",
		11133: "invalid request parameters",
		11134: "model provider temporarily unavailable",
		11135: "invalid image data; replace the image",
		11140: "account has been restricted due to unusual activity",
		11150: "reasoning effort unsupported",
		11158: "model not available to this account",
	}
	if phrase := known[code]; phrase != "" {
		return fmt.Sprintf("%s (code %d)", phrase, code)
	}
	if status == http.StatusForbidden && ratelimit.IsRestriction(text) {
		return "account has been restricted due to unusual activity (code 11140)"
	}
	if status == http.StatusTooManyRequests {
		phrase := "rate limit reached"
		reset, hasReset := ratelimit.ParseReset(text)
		switch {
		case ratelimit.IsCap(text):
			phrase = "model quota reached (code 6004)"
		case ratelimit.IsAccountLevel(text, hasReset):
			phrase = "account rate limit reached"
		case ratelimit.IsSoftShape(text):
			phrase = "usage exceeds frequency limit"
		}
		if hasReset {
			phrase += "; reset at " + reset.UTC().Format(time.RFC3339)
		}
		return phrase
	}
	lower := strings.ToLower(text)
	has := func(parts ...string) bool {
		for _, part := range parts {
			if strings.Contains(lower, part) {
				return true
			}
		}
		return false
	}
	switch {
	case has("context length", "context_length", "prompt too long", "too many tokens", "maximum context"):
		return "request context exceeds the model's maximum context length"
	case has("number of images exceeds", "maximum allowed of", "too many images"):
		if n := extractMaxImagesLimit(lower); n != "" {
			return fmt.Sprintf("request exceeds the model's maximum allowed number of images (max %s)", n)
		}
		return "request exceeds the model's maximum allowed number of images"
	case has("image input is not enabled"):
		return "image input is not supported by this model"
	case has("no such model", "model not found", "unsupported model"):
		return "model not found or unsupported by upstream"
	case has("session") && has("not found", "expired"):
		return "account session expired at upstream"
	case status == http.StatusForbidden && has("waf"):
		return "upstream WAF rejected the request"
	case status == http.StatusForbidden:
		return "content rejected by upstream policy"
	case status == http.StatusUnauthorized:
		return "upstream authentication failed"
	case status == http.StatusPaymentRequired:
		return "insufficient account credits"
	case status == http.StatusBadRequest, status == http.StatusUnprocessableEntity:
		return "invalid request parameters"
	case status == http.StatusRequestEntityTooLarge:
		return "request payload exceeds the upstream limit"
	case status >= 500:
		return "upstream service unavailable"
	default:
		return "upstream rejected the request"
	}
}

// withUpstreamCode appends the vendor code to a client-facing message. Callers
// that only render `error.message` (most SDKs) otherwise lose the one piece of
// information that separates two failures with the same HTTP status.
func withUpstreamCode(message, code string) string {
	if code == "" || strings.Contains(message, code) {
		return message
	}
	return message + " (" + code + ")"
}

// extractMaxImagesLimit parses a pure-digit ceiling from phrases like
// "maximum allowed of 20." without ever echoing arbitrary upstream text.
func extractMaxImagesLimit(lower string) string {
	const marker = "maximum allowed of "
	idx := strings.Index(lower, marker)
	if idx < 0 {
		return ""
	}
	rest := lower[idx+len(marker):]
	end := 0
	for end < len(rest) && end < 6 && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	return rest[:end]
}
