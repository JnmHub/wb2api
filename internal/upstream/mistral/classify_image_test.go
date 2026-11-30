package mistral

import (
	"testing"
	"time"
)

// The bodies below are the literal ones the live upstream answered with on
// 2026-11-29 for an over-limit and a malformed request.
func TestClassifyImageCeilingIsARejectedBody(t *testing.T) {
	body := []byte(`{"object":"error","message":"Total number of images exceeds the maximum allowed of 8.","type":"invalid_request_invalid_args","param":null,"code":"3051","raw_status_code":400}`)
	v := Classify(400, body, time.Now())
	if v.Class != ClassRejected {
		t.Fatalf("Class = %v, want ClassRejected", v.Class)
	}
	if v.Code != 3051 {
		t.Fatalf("Code = %d, want 3051", v.Code)
	}
	// The key is healthy: the caller must not park the account.
	if v.Class == ClassKeyDead || v.Class == ClassQuota {
		t.Fatal("an image ceiling must never park a key")
	}
}

func TestClassifyShapeRefusalsAreRejected(t *testing.T) {
	cases := []struct {
		status int
		body   string
	}{
		{400, `{"object":"error","message":"reasoning_effort 'medium' is not supported for this model; supported values: ['low', 'high', 'max']","type":"invalid_request_invalid_args","code":"3051","raw_status_code":400}`},
		{422, `{"object":"error","message":{"detail":[{"type":"extra_forbidden","loc":["body","thinking"],"msg":"Extra inputs are not permitted"}]},"type":"invalid_request_error","raw_status_code":422}`},
		{400, `{"object":"error","message":"reasoning_effort is not enabled for this model","type":"invalid_request_invalid_args","code":"3051","raw_status_code":400}`},
	}
	for _, c := range cases {
		if got := Classify(c.status, []byte(c.body), time.Now()); got.Class != ClassRejected {
			t.Fatalf("status %d -> %v, want ClassRejected (%s)", c.status, got.Class, c.body)
		}
	}
}

func TestClassifyStillParksOnQuotaAndAuth(t *testing.T) {
	// The new shape branch must not swallow the budget or auth verdicts.
	if got := Classify(402, []byte(`{"message":"payment required"}`), time.Now()); got.Class != ClassQuota {
		t.Fatalf("402 -> %v, want ClassQuota", got.Class)
	}
	if got := Classify(401, []byte(`{"message":"Unauthorized"}`), time.Now()); got.Class != ClassKeyDead {
		t.Fatalf("401 -> %v, want ClassKeyDead", got.Class)
	}
	if got := Classify(429, []byte(`{"message":"rate limit exceeded"}`), time.Now()); got.Class != ClassRateLimited {
		t.Fatalf("429 -> %v, want ClassRateLimited", got.Class)
	}
	if got := Classify(200, []byte(`{}`), time.Now()); got.Class != ClassOK {
		t.Fatalf("200 -> %v, want ClassOK", got.Class)
	}
}
