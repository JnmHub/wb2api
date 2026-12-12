package googleai

import (
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrorClass is the gateway-level verdict for one Google Interactions HTTP error.
type ErrorClass int

const (
	ClassUnknown ErrorClass = iota
	ClassAuth               // 401: refresh token once and replay
	ClassIneligible         // 403: Google account has no eligible AI Ultra plan
	ClassBurst              // 429: per-minute burst limit (retry after Wait, default 15s)
	ClassAllowance          // 429/402: monthly or daily allowance reached (park account until reset)
	ClassUnavailable        // 429/400: model or feature not supported on this plan
	ClassRegion             // 400: region not supported
	ClassRejected           // 400: client payload error (stop without burning other accounts)
	ClassTransient          // 503/504: transient upstream fault
)

// Verdict describes how the pool scheduler should react to an upstream error.
type Verdict struct {
	Class   ErrorClass
	Message string
	Wait    time.Duration
	ResetAt time.Time
}

type rpcErrorEnvelope struct {
	Error json.RawMessage `json:"error"`
}

type rpcErrorObject struct {
	Code    int              `json:"code"`
	Message string           `json:"message"`
	Status  string           `json:"status"`
	Details []rpcErrorDetail `json:"details"`
}

type rpcErrorDetail struct {
	Type       string         `json:"@type"`
	RetryDelay string         `json:"retryDelay"`
	Violations []rpcViolation `json:"violations"`
}

type rpcViolation struct {
	QuotaID    string `json:"quotaId"`
	QuotaValue any    `json:"quotaValue"`
}

var (
	reAllowanceID    = regexp.MustCompile(`Month|Per30Days|Week|PerDay`)
	reAllowanceMsg   = regexp.MustCompile(`(?i)reached (?:your monthly|today's) .*?(?:allowance|limit)`)
	reSanitizedLimit = regexp.MustCompile(`(?i)rate limit exceeded(?: for model \S+)? \((?:limit: (\d+) )?(?:tokens|requests|usage|allowance) per (?:month|day)\)`)
	reUpgradeOnly    = regexp.MustCompile(`(?i)please upgrade your tier`)
	reRetryInPhrase  = regexp.MustCompile(`(?i)please retry in`)
	reUnsupported400 = regexp.MustCompile(`(?i)not supported for per-user quota|(?:isn't|aren't) supported for this request`)
	reRegion400      = regexp.MustCompile(`(?i)location is not supported|not available in your current location`)
	reConfig403      = regexp.MustCompile(`(?i)scope|SERVICE_DISABLED|serviceusage|oauth client is not authorized`)
	reDurationOuter  = regexp.MustCompile(`(?i)^((?:\d+(?:\.\d+)?[hms])+)$|retry in ((?:\d+(?:\.\d+)?[hms])+)`)
	reDurationPart   = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)([hms])`)
)

// Classify turns an upstream HTTP status, optional Retry-After header and raw
// body into a structured scheduling verdict, matching OpenCode's google-ai-plan
// error rules.
func Classify(status int, retryAfterHdr string, body []byte, now time.Time) Verdict {
	if now.IsZero() {
		now = time.Now()
	}
	if status == http.StatusUnauthorized {
		return Verdict{Class: ClassAuth, Message: "Google access token rejected (HTTP 401)"}
	}
	if status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout {
		return Verdict{Class: ClassTransient, Message: "Google upstream temporarily unavailable"}
	}

	msg, details := parseRPCError(body)
	bodyText := string(body)

	switch status {
	case http.StatusTooManyRequests:
		waitSec := parseRetryAfter(retryAfterHdr, now)
		if waitSec <= 0 {
			for _, d := range details {
				if strings.HasSuffix(d.Type, "google.rpc.RetryInfo") && d.RetryDelay != "" {
					if w := parseDurationSeconds(d.RetryDelay); w > 0 {
						waitSec = w
						break
					}
				}
			}
		}
		if waitSec <= 0 {
			waitSec = parseDurationSeconds(msg)
		}

		var violations []rpcViolation
		for _, d := range details {
			if strings.HasSuffix(d.Type, "google.rpc.QuotaFailure") {
				violations = append(violations, d.Violations...)
			}
		}
		var primaryViolation *rpcViolation
		for i := range violations {
			if reAllowanceID.MatchString(violations[i].QuotaID) {
				primaryViolation = &violations[i]
				break
			}
		}
		if primaryViolation == nil && len(violations) > 0 {
			primaryViolation = &violations[0]
		}

		allowance := reAllowanceMsg.MatchString(msg)
		sanitized := reSanitizedLimit.FindStringSubmatch(msg)
		upgradeOnly := reUpgradeOnly.MatchString(msg) && !reRetryInPhrase.MatchString(msg) && waitSec <= 0
		zeroQuota := (len(sanitized) > 1 && sanitized[1] == "0") ||
			(!allowance && ((primaryViolation != nil && quotaValueIsZero(primaryViolation.QuotaValue)) || upgradeOnly))

		if zeroQuota {
			return Verdict{
				Class:   ClassUnavailable,
				Message: "This model or feature isn't available on the Google AI Ultra plan.",
			}
		}
		isAllowance := allowance || len(sanitized) > 0 || (primaryViolation != nil && reAllowanceID.MatchString(primaryViolation.QuotaID)) || waitSec >= 300
		if !isAllowance {
			wait := 15 * time.Second
			if waitSec > 0 {
				wait = time.Duration(math.Ceil(waitSec)) * time.Second
			}
			return Verdict{
				Class:   ClassBurst,
				Message: "Google is limiting requests right now; cooling model briefly.",
				Wait:    wait,
				ResetAt: now.Add(wait),
			}
		}
		v := Verdict{
			Class:   ClassAllowance,
			Message: "Google AI Ultra monthly/daily allowance reached.",
		}
		if waitSec >= 300 {
			v.Wait = time.Duration(math.Ceil(waitSec)) * time.Second
			v.ResetAt = now.Add(v.Wait)
		}
		return v

	case http.StatusPaymentRequired:
		return Verdict{Class: ClassAllowance, Message: firstNonEmpty(msg, "Google AI Ultra allowance exhausted")}

	case http.StatusForbidden:
		if reConfig403.MatchString(bodyText) {
			return Verdict{Class: ClassRejected, Message: firstNonEmpty(msg, "Google OAuth client or API scope rejected")}
		}
		return Verdict{
			Class:   ClassIneligible,
			Message: "Google account does not have an eligible Google AI Ultra plan.",
		}

	case http.StatusBadRequest:
		if reUnsupported400.MatchString(msg) {
			return Verdict{
				Class:   ClassUnavailable,
				Message: "This model or feature isn't supported on Google AI Ultra per-user quota.",
			}
		}
		if reRegion400.MatchString(msg) {
			return Verdict{
				Class:   ClassRegion,
				Message: "Gemini API access isn't available in the proxy/egress region.",
			}
		}
		return Verdict{Class: ClassRejected, Message: firstNonEmpty(msg, "invalid request parameters")}
	}
	return Verdict{Class: ClassUnknown, Message: msg}
}

func parseRPCError(body []byte) (string, []rpcErrorDetail) {
	var env rpcErrorEnvelope
	if json.Unmarshal(body, &env) != nil || len(env.Error) == 0 {
		return "", nil
	}
	var s string
	if json.Unmarshal(env.Error, &s) == nil {
		return s, nil
	}
	var obj rpcErrorObject
	if json.Unmarshal(env.Error, &obj) == nil {
		return obj.Message, obj.Details
	}
	return "", nil
}

func quotaValueIsZero(v any) bool {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x) == "0"
	case float64:
		return x == 0
	case json.Number:
		return x.String() == "0"
	}
	return false
}

func parseRetryAfter(hdr string, now time.Time) float64 {
	hdr = strings.TrimSpace(hdr)
	if hdr == "" {
		return 0
	}
	if secs, err := strconv.ParseFloat(hdr, 64); err == nil && secs > 0 && !math.IsNaN(secs) && !math.IsInf(secs, 0) {
		return secs
	}
	if t, err := http.ParseTime(hdr); err == nil {
		if d := t.Sub(now).Seconds(); d > 0 {
			return d
		}
	}
	return 0
}

func parseDurationSeconds(text string) float64 {
	m := reDurationOuter.FindStringSubmatch(strings.TrimSpace(text))
	if len(m) == 0 {
		return 0
	}
	val := m[1]
	if val == "" {
		val = m[2]
	}
	if val == "" {
		return 0
	}
	var total float64
	for _, part := range reDurationPart.FindAllStringSubmatch(val, -1) {
		n, err := strconv.ParseFloat(part[1], 64)
		if err != nil {
			continue
		}
		switch strings.ToLower(part[2]) {
		case "h":
			total += n * 3600
		case "m":
			total += n * 60
		case "s":
			total += n
		}
	}
	return total
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return b
}
