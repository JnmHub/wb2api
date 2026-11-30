package codearts

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// ChatError is a CodeArts business fault carried in a successful HTTP reply.
// Body is used internally for routing and diagnostics. Error exposes only the
// vendor code so a fault cannot leak arbitrary upstream details to clients.
type ChatError struct {
	Status int
	Code   string
	Body   []byte
	// Diagnostic contains only a recognized vendor reason safe for clients and the ledger.
	Diagnostic string
}

func (e *ChatError) Error() string {
	if e.Code == "" {
		return "CodeArts chat failed"
	}
	return "CodeArts chat failed (" + e.Code + ")"
}

// ParseChatError identifies both the CodeArts business envelope and the
// OpenAI-compatible error object used by some upstream routes.
func ParseChatError(data []byte) *ChatError {
	var frame struct {
		Code  json.RawMessage `json:"error_code"`
		Msg   string          `json:"error_msg"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(data, &frame) != nil {
		return nil
	}
	code := chatErrorCode(frame.Code)
	switch strings.ToLower(code) {
	case "0", "00", "0000", "success", "ok":
		code = ""
	}
	detail := frame.Msg
	var nestedMessage, param string
	if raw := string(bytes.TrimSpace(frame.Error)); raw != "" && raw != "null" && raw != "false" && raw != `""` {
		var nested struct {
			Code    json.RawMessage `json:"code"`
			Type    string          `json:"type"`
			Message string          `json:"message"`
			Param   json.RawMessage `json:"param"`
		}
		if json.Unmarshal([]byte(raw), &nested) == nil {
			if code == "" {
				code = chatErrorCode(nested.Code)
				if code == "" {
					code = nested.Type
				}
			}
			if detail == "" {
				detail = nested.Message
			}
			nestedMessage = nested.Message
			if code == ModelArtsInvalidRequestCode {
				_ = json.Unmarshal(nested.Param, &param)
			}
		}
	} else if code == "" {
		return nil
	}

	fault := &ChatError{Status: chatErrorStatus(code, detail, data), Code: safeChatErrorCode(code), Body: bytes.Clone(data)}
	if code == ModelArtsInvalidRequestCode {
		fault.Diagnostic = modelArtsDiagnostic(detail)
		if fault.Diagnostic == "" && nestedMessage != detail {
			fault.Diagnostic = modelArtsDiagnostic(nestedMessage)
		}
		if fault.Diagnostic == "" && len(param) <= 128 && modelArtsParam.MatchString(param) {
			fault.Diagnostic = code + ": invalid parameter " + param
		}
	}
	return fault
}

// ModelArtsInvalidRequestCode covers several independent validation errors.
const ModelArtsInvalidRequestCode = "InferHub.ModelArts.81001.400"

var modelArtsInputLimit = regexp.MustCompile(`(?i)^input token limit is ([1-9][0-9]{0,8})[.!]?$`)
var modelArtsParam = regexp.MustCompile(`^(?:max_tokens|max_completion_tokens|tool_choice|parallel_tool_calls|temperature|top_p|reasoning_effort|thinking(?:\.type)?` +
	`|tools(?:\[[0-9]{1,6}\]\.function\.(?:name|parameters))?` +
	`|messages(?:\[[0-9]{1,6}\]\.(?:role|content|tool_call_id|reasoning_content|tool_calls\[[0-9]{1,6}\]\.(?:id|function\.(?:name|arguments))))?)$`)
var modelArtsToolPair = regexp.MustCompile("^messages\\.[0-9]{1,7}(?:\\.[0-9]{1,7})?: `tool_use` ids were found without `tool_result` blocks immediately after: [A-Za-z0-9_-]{1,128}(?:, [A-Za-z0-9_-]{1,128})*$")

// Recognize only the provider's error field. Echoed request data, tool IDs
// and image URLs must never be copied to the client or the ledger.
func modelArtsDiagnostic(detail string) string {
	const code = ModelArtsInvalidRequestCode
	if len(detail) > 4096 {
		return ""
	}
	detail = strings.TrimSpace(detail)
	prefixed := strings.TrimPrefix(detail, "上游报告 ")
	if rest, ok := strings.CutPrefix(prefixed, code+":"); ok {
		detail = strings.TrimSpace(rest)
	} else if rest, ok := strings.CutPrefix(prefixed, code+"："); ok {
		detail = strings.TrimSpace(rest)
	}
	if parts := modelArtsInputLimit.FindStringSubmatch(detail); len(parts) != 0 {
		return code + ": input token limit is " + parts[1]
	}
	switch {
	case detail == "the content of image_url.url field is unsafe":
		return code + ": the content of image_url.url field is unsafe"
	case modelArtsToolPair.MatchString(detail):
		return code + ": tool_use must be followed immediately by matching tool_result blocks"
	default:
		return ""
	}
}

func safeChatErrorCode(code string) string {
	if len(code) > 96 {
		return ""
	}
	for _, c := range code {
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != '-' {
			return ""
		}
	}
	return code
}

func chatErrorCode(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	if _, err := strconv.Atoi(string(raw)); err == nil {
		return string(raw)
	}
	return ""
}

func chatErrorStatus(code, detail string, body []byte) int {
	code = strings.ToLower(code)
	detail = strings.ToLower(detail)
	switch {
	case code == "inferhub.4291.200", code == "insufficient_quota",
		strings.Contains(detail, "insufficient quota"),
		strings.Contains(detail, "quota exhausted"),
		strings.Contains(detail, "out of credits"),
		strings.Contains(detail, "insufficient credits"),
		strings.Contains(detail, "额度已用尽"),
		strings.Contains(detail, "积分已耗尽"),
		strings.Contains(detail, "积分不足"):
		return http.StatusPaymentRequired
	case IsModelAccessError(body):
		return http.StatusForbidden
	case IsFatalRequestError(body), code == "invalid_request_error":
		return http.StatusBadRequest
	case code == "invalid_api_key", code == "authentication_error":
		return http.StatusUnauthorized
	case code == "rate_limit_exceeded", strings.Contains(code, ".429"), strings.Contains(detail, "rate limit"):
		return http.StatusTooManyRequests
	}
	last := code[strings.LastIndexByte(code, '.')+1:]
	if status, err := strconv.Atoi(last); err == nil && status >= 400 && status <= 599 {
		return status
	}
	return http.StatusBadGateway
}
