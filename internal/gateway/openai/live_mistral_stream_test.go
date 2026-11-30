package openai

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"wb2api/internal/realm"
	"wb2api/internal/upstream/mistral"
)

// TestLiveMistralStream relays a real mistral SSE response through the adapter
// and prints the frames a client would actually receive.
//
//	WB_MISTRAL_LIVE_KEY=mstrl_... go test ./internal/gateway/openai/ -run LiveMistral -v
func TestLiveMistralStream(t *testing.T) {
	key := mistral.StripBearer(os.Getenv("WB_MISTRAL_LIVE_KEY"))
	if key == "" {
		t.Skip("WB_MISTRAL_LIVE_KEY not set")
	}
	for _, model := range []string{"zai-glm-5-3", "mistral-vibe-cli-latest"} {
		body := `{"model":"` + model + `","messages":[{"role":"user","content":"用一句话回答：1+1=?"}],"stream":true,"max_tokens":48,"reasoning_effort":"low"}`
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.mistral.ai/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			t.Fatalf("%s: %v", model, err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			cancel()
			t.Fatalf("%s: HTTP %d", model, resp.StatusCode)
		}
		raw := &request{realm: realm.Mistral}
		adapter := mistralStreamBody(raw, resp.Body)
		buf := make([]byte, 512)
		var out strings.Builder
		for {
			n, err := adapter.Read(buf)
			out.Write(buf[:n])
			if err != nil {
				break
			}
		}
		resp.Body.Close()
		cancel()
		text := out.String()
		if strings.Contains(text, `"p":"`) {
			t.Fatalf("%s: padding field leaked through:\n%s", model, text)
		}
		if !strings.Contains(text, "[DONE]") {
			t.Fatalf("%s: stream lost its terminator:\n%s", model, text)
		}
		t.Logf("=== %s ===\n%s", model, truncate(text, 1200))
	}
}
