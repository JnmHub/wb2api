package mistral

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"wb2api/internal/jsonx"
)

// TestLiveImageCeiling proves the trim is what keeps a long screenshot
// conversation alive: the raw body is refused (400 / 3051) and the very same
// body after PrepareBody is accepted.
//
//	WB_MISTRAL_LIVE_KEY=mstrl_... go test ./internal/upstream/mistral/ -run LiveImage -v
func TestLiveImageCeiling(t *testing.T) {
	key := StripBearer(os.Getenv("WB_MISTRAL_LIVE_KEY"))
	if key == "" {
		t.Skip("WB_MISTRAL_LIVE_KEY not set")
	}
	payload := jsonx.NewObj()
	payload.Set("model", "mistral-small-latest")
	payload.Set("max_tokens", 8)
	parts := []any{map[string]any{"type": "text", "text": "how many images did you receive?"}}
	for i := 0; i < 12; i++ {
		parts = append(parts, map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": dataURL},
		})
	}
	payload.Set("messages", []any{map[string]any{"role": "user", "content": parts}})

	raw, err := jsonx.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	status, message := postChat(t, key, raw)
	if status == 200 {
		t.Fatalf("the raw body was accepted; the ceiling moved and the trim is now wrong\n%s", raw[:200])
	}
	if !strings.Contains(strings.ToLower(message), "images exceeds") {
		t.Fatalf("raw body refused with an unexpected reason: %d %s", status, message)
	}
	t.Logf("raw body: HTTP %d %s", status, message)

	body, _, err := PrepareBody(payload, "mistral-small-latest", 0)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	msgs, _ := decoded["messages"].([]any)
	if got := CountImages(msgs); got != DefaultMaxRequestImages {
		t.Fatalf("prepared body carries %d images, want %d", got, DefaultMaxRequestImages)
	}
	status, message = postChat(t, key, body)
	if status != 200 {
		t.Fatalf("prepared body refused: HTTP %d %s", status, message)
	}
	t.Logf("prepared body (8 images): HTTP %d", status)
}
