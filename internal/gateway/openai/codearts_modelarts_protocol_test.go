package openai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"
)

func TestCodeArtsModelArtsErrorAcrossHTTPAndStream(t *testing.T) {
	const (
		code = "InferHub.ModelArts.81001.400"
		// sub2api matches the entire message to distinguish a confirmed input limit
		// from other rejections sharing the same vendor code.
		limitMessage   = code + ": input token limit is 1048576"
		genericMessage = "upstream 400: invalid request parameters (" + code + ")"
		limitBody      = `{"error_code":"` + code + `","error_msg":"input token limit is 1048576","details":{"input":"private-prompt-marker"}}`
		genericBody    = `{"error_code":"` + code + `","details":{"input":"private-prompt-marker","note":"input token limit is 1048576"}}`
	)

	for _, tc := range []struct {
		name         string
		upstreamBody string
		sse          bool
		partial      bool
		wantMessage  string
	}{
		{"HTTP 400 with input limit", limitBody, false, false, limitMessage},
		{"first SSE frame with input limit", limitBody, true, false, limitMessage},
		{"input limit after visible output", limitBody, true, true, limitMessage},
		{"vendor code without a reason", genericBody, false, false, genericMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newCodeartsEnv(t, func(w http.ResponseWriter, _ *http.Request) {
				if !tc.sse {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, tc.upstreamBody)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if tc.partial {
					fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"partial"}}]}`+"\n\n")
				}
				fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", tc.upstreamBody)
			})
			// Keep a second account selectable so an accidental retry is observable.
			second := *env.h.Pool.Get("hw-1").Record()
			second.UID = "hw-2"
			env.h.Pool.Add(&second)

			resp := env.post(t, `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"test"}],"stream":true}`)
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(raw, []byte("[DONE]")) || bytes.Contains(raw, []byte("private-prompt-marker")) {
				t.Fatalf("unexpected successful terminator or private detail: %s", raw)
			}
			payload := raw
			if tc.partial {
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("already committed response: HTTP %d: %s", resp.StatusCode, raw)
				}
				frames := chatSSEPayloads(t, raw)
				if len(frames) != 2 || !bytes.Contains(frames[0], []byte(`"content":"partial"`)) {
					t.Fatalf("want partial text followed by a single error: %s", raw)
				}
				payload = frames[1]
			} else if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("want HTTP 400 before output: HTTP %d: %s", resp.StatusCode, raw)
			}
			var body struct {
				Error apiError `json:"error"`
			}
			if err := json.Unmarshal(payload, &body); err != nil {
				t.Fatal(err)
			}
			if body.Error.Message != tc.wantMessage || body.Error.UpstreamCode != code {
				t.Fatalf("unexpected client error: %+v", body.Error)
			}
			select {
			case ev := <-env.events:
				wantDiagnostic := ""
				if tc.wantMessage == limitMessage {
					wantDiagnostic = limitMessage
				}
				if ev.Outcome == "completed" || ev.UpstreamCode != code || ev.UpstreamDiagnostic != wantDiagnostic {
					t.Fatalf("unexpected usage outcome=%q, code=%q, diagnostic=%q", ev.Outcome, ev.UpstreamCode, ev.UpstreamDiagnostic)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("missing usage event for upstream failure")
			}
			if got := env.hits.Load(); got != 1 {
				t.Fatalf("upstream attempts = %d, want 1", got)
			}
		})
	}
}
