package mistral

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"wb2api/internal/jsonx"
)

// TestLiveImageCeilingPerModel pins the per-model ceilings that were measured
// on a live key on 2026-11-29. It fails loudly if the upstream changes one,
// which is exactly when the trim would start throwing away images it did not
// have to, or start letting a request through that gets refused.
//
//	WB_MISTRAL_LIVE_KEY=mstrl_... go test ./internal/upstream/mistral/ -run LiveImagePerModel -v
func TestLiveImageCeilingPerModel(t *testing.T) {
	key := StripBearer(os.Getenv("WB_MISTRAL_LIVE_KEY"))
	if key == "" {
		t.Skip("WB_MISTRAL_LIVE_KEY not set")
	}
	cases := []struct {
		model string
		cap   int
		// imageInput is false for models the upstream rejects with "Image
		// input is not enabled for this model". Measured: zai-glm-5-3 is
		// image-less, devstral-latest is NOT (it accepts images like any other
		// 8-image model, despite Input:["text"] in the preset).
		imageInput bool
	}{
		{"mistral-small-latest", 8, true},
		{"mistral-medium-latest", 8, true},
		{"mistral-vibe-cli-latest", 8, true},
		{"zai-glm-5-3-flash", 8, true},
		{"devstral-latest", 8, true},
		{"deepseek-v4-1-flash-1017", 20, true},
		{"mistral-large-4", 100, true},
		{"zai-glm-5-3", 0, false},
	}
	for _, c := range cases {
		t.Run(c.model, func(t *testing.T) {
			// One image over the stated ceiling must be refused with the
			// exact number the client-side cap already assumes.
			over := c.cap + 1
			if !c.imageInput {
				over = 1
			}
			status, message, err := postModelImages(key, c.model, over)
			if err != nil {
				// A dropped connection is a network hiccup, not a verdict on
				// the ceiling: skip this model instead of failing the suite.
				t.Skipf("network error probing %s with %d images: %v", c.model, over, err)
			}
			if c.imageInput {
				if status == 200 {
					t.Fatalf("%s accepted %d images; MaxRequestImages says %d", c.model, over, c.cap)
				}
				want := fmt.Sprintf("maximum allowed of %d", c.cap)
				if !strings.Contains(message, want) {
					t.Fatalf("%s refused %d images with %q, want %q", c.model, over, message, want)
				}
				// And exactly the ceiling must pass, or the cap is too high.
				ok, msg, err := postModelImages(key, c.model, c.cap)
				if err != nil {
					t.Skipf("network error probing %s with %d images: %v", c.model, c.cap, err)
				}
				if ok != 200 {
					t.Fatalf("%s refused exactly %d images: HTTP %d %s", c.model, c.cap, ok, msg)
				}
			} else if status == 200 {
				t.Fatalf("%s accepted an image; it is listed as image-less", c.model)
			}
			if got := MaxRequestImages(c.model); c.imageInput && got != c.cap {
				t.Fatalf("MaxRequestImages(%q) = %d, live ceiling is %d", c.model, got, c.cap)
			}
		})
	}
}

// postModelImages sends n identical 1x1 PNGs in one user message. A transport
// error is returned, not fatal: the upstream drops connections under burst.
func postModelImages(key, model string, n int) (int, string, error) {
	payload := jsonx.NewObj()
	payload.Set("model", model)
	payload.Set("max_tokens", 4)
	parts := []any{map[string]any{"type": "text", "text": "count"}}
	for i := 0; i < n; i++ {
		parts = append(parts, map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": dataURL},
		})
	}
	payload.Set("messages", []any{map[string]any{"role": "user", "content": parts}})
	raw, err := jsonx.Marshal(payload)
	if err != nil {
		return 0, "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, LlmBase()+ChatPath, bytes.NewReader(raw))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	var doc map[string]any
	body := new(bytes.Buffer)
	_, _ = body.ReadFrom(resp.Body)
	_ = json.Unmarshal(body.Bytes(), &doc)
	message, _ := doc["message"].(string)
	return resp.StatusCode, message, nil
}
