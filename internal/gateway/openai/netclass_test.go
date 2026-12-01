package openai

import (
	"errors"
	"testing"
)

func TestIsTransientHTTP2Markers(t *testing.T) {
	cases := []string{
		"stream error: stream ID 19; PROTOCOL_ERROR; received from peer",
		"http2: server sent GOAWAY and closed the connection; LastStreamID=41, ErrCode=NO_ERROR",
		"stream error: stream ID 7; INTERNAL_ERROR",
		"http2: client connection lost",
		"PROTOCOL_ERROR",
	}
	for _, msg := range cases {
		if !isTransient(errors.New(msg)) {
			t.Errorf("isTransient(%q) = false, want true", msg)
		}
	}
	if isTransient(errors.New("permission denied")) {
		t.Errorf("isTransient(permission denied) = true, want false")
	}
}
