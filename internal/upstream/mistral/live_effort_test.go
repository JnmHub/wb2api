package mistral

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"
	"wb2api/internal/jsonx"
)

// TestLiveEffortMatrix sends every preset model at every client-requested level
// through NormalizeBody and asserts the upstream accepts the result (HTTP 200).
// It is the regression guard for the measured ladder: a clamp that drifts from
// what the upstream advertises shows up here as a 400 code 3051.
//
//	WB_MISTRAL_LIVE_KEY=mstrl_... go test ./internal/upstream/mistral/ -run LiveEffort -v
func TestLiveEffortMatrix(t *testing.T) {
	key := StripBearer(os.Getenv("WB_MISTRAL_LIVE_KEY"))
	if key == "" {
		t.Skip("WB_MISTRAL_LIVE_KEY not set")
	}
	levels := []string{"", "none", "low", "medium", "high", "max"}
	for _, preset := range DefaultModels() {
		for _, want := range levels {
			payload := jsonx.NewObj()
			payload.Set("model", preset.ID)
			payload.Set("messages", []any{map[string]any{"role": "user", "content": "hi"}})
			payload.Set("max_tokens", 4)
			if want != "" {
				payload.Set("reasoning_effort", want)
			}
			body, _, err := PrepareBody(payload, preset.ID, 0)
			if err != nil {
				t.Fatalf("%s/%s: PrepareBody: %v", preset.ID, want, err)
			}
			status, message := postChat(t, key, body)
			if status != http.StatusOK {
				t.Fatalf("%s asked=%q -> HTTP %d: %s\nbody=%s", preset.ID, want, status, message, body)
			}
			time.Sleep(150 * time.Millisecond)
		}
	}
}

func postChat(t *testing.T, key string, body []byte) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, LlmBase()+ChatPath, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(resp.Body)
	var payload map[string]any
	_ = json.Unmarshal(buf.Bytes(), &payload)
	message, _ := payload["message"].(string)
	return resp.StatusCode, message
}
