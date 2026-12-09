package mistral

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Errors callers must translate into account state.
var (
	// ErrKeyRejected marks a key the upstream refused for authentication: there is no
	// refresh for an opaque API key, so the only repair is a new key.
	ErrKeyRejected = errors.New("mistral API Key 被上游拒绝")
	// ErrNoCredential marks a record that carries no key at all.
	ErrNoCredential = errors.New("mistral 账号缺少 API Key")
	// ErrEmptyBody marks a payload that cannot be rendered.
	ErrEmptyBody = errors.New("mistral 请求体为空")
	// ErrUnknownModel marks a model this channel does not serve.
	ErrUnknownModel = errors.New("mistral 渠道不提供该模型")
)

// Class is the action class of one upstream failure. The gateway maps it onto
// the pool's existing machinery; the channel must not invent new scheduling
// semantics.
type Class int

const (
	// ClassOK means the response is not an error.
	ClassOK Class = iota
	// ClassKeyDead asks for the key to be parked (no refresh exists).
	ClassKeyDead
	// ClassQuota means the key's budget is gone: park the key, not the model.
	ClassQuota
	// ClassRateLimited is a short-lived throttle: cool the model, keep the key.
	ClassRateLimited
	// ClassBlocked is the upstream content review: the key is healthy, retrying
	// with the same prompt is pointless.
	ClassBlocked
	// ClassRejected is a request the upstream refuses on its shape alone (an
	// image ceiling, a schema violation). The key and the model are healthy:
	// failover would only burn another account on the same body.
	ClassRejected
	// ClassFatal is everything else: surface it as-is.
	ClassFatal
)

// Verdict is one classification result.
type Verdict struct {
	Class   Class
	Code    int
	Message string
	// Reset is when a rate-limited model may be retried (zero = unknown).
	Reset time.Time
}

// BlockedMarkers are the phrases Mistral's moderation answers with.
var BlockedMarkers = []string{
	"content policy",
	"moderation",
	"safety",
	"flagged",
	"unsafe content",
}

var quotaMarkers = []string{
	"insufficient", "quota", "credit", "balance", "budget", "payment required",
	"exceeded your", "monthly limit", "out of credits",
}

var rateMarkers = []string{"rate limit", "too many requests", "rate_limited", "429"}

// ImageLimitMarkers are the phrases the upstream uses when a request carries
// more images than it accepts. Checked before the moderation markers because
// both include the word "maximum"/"exceeds" territory and the image verdict is
// a shape error, not a content verdict.
var ImageLimitMarkers = []string{
	"number of images exceeds",
	"maximum allowed of",
	"too many images",
}

// ShapeMarkers are the remaining request-shape refusals: they describe the body
// the client sent, so no account in the pool can serve it.
var ShapeMarkers = []string{
	"extra_forbidden",
	"extra inputs are not permitted",
	"union_tag_invalid",
	"literal_error",
	"invalid_request_invalid_args",
	"is not enabled for this model",
	"is not supported for this model",
	"not supported for this model",
	"supported values",
	"must be one of",
	"input should be a valid",
	"field required",
}

// Classify maps one upstream error onto an action class. body is the raw
// response (may be empty or non-JSON); status is the HTTP status.
func Classify(status int, body []byte, now time.Time) Verdict {
	out := Verdict{}
	codeText := ""
	if len(body) > 0 {
		obj := map[string]any{}
		if err := json.Unmarshal(body, &obj); err == nil {
			out.Message = errorMessage(obj)
			codeText = strings.ToLower(codeTextOf(obj))
			if code, ok := businessCode(obj); ok {
				out.Code = code
			}
			if out.Message == "" {
				out.Message = strings.TrimSpace(string(body))
			}
		} else {
			out.Message = strings.TrimSpace(string(body))
		}
	}
	lowered := strings.ToLower(out.Message)
	if status == 401 {
		out.Class = ClassKeyDead
		return out
	}

	if status == 0 {
		out.Class = ClassFatal
		return out
	}
	quota := containsAny(lowered, quotaMarkers) || codeText == "insufficient_quota"
	// A body the upstream will refuse from every key: report it, do not rotate.
	// The explicit markers are needed because code 3051 covers BOTH "level not
	// supported" and "too many images", while raw_status_code 422 covers
	// "extra field" -- none of which a different account would fix.
	if status == 422 || (status >= 400 && status < 500 && (containsAny(lowered, ImageLimitMarkers) || containsAny(lowered, ShapeMarkers))) {
		out.Class = ClassRejected
		return out
	}
	switch {
	case status == 402 || (status == 403 && quota):
		// 402 is the only exact budget signal an API key gets.
		out.Class = ClassQuota
		return out
	case status == 403:
		out.Class = ClassKeyDead
		return out
	case quota:
		out.Class = ClassQuota
		return out
	case status == 429:
		out.Class = ClassRateLimited
		if containsAny(lowered, rateMarkers) || codeText == "rate_limited" {
			out.Reset = now.Add(time.Minute)
		}
		return out
	case status >= 400 && containsAny(lowered, BlockedMarkers):
		out.Class = ClassBlocked
		return out
	case status < 400:
		out.Class = ClassOK
		return out
	}
	out.Class = ClassFatal
	return out
}

func containsAny(haystack string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(haystack, strings.ToLower(n)) {
			return true
		}
	}
	return false
}
