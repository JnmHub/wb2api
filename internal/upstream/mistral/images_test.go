package mistral

import (
	"encoding/json"
	"testing"

	"wb2api/internal/jsonx"
)

// dataURL is a 1x1 PNG; the upstream counts it exactly like an https URL.
const dataURL = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

func imgPart(url string) map[string]any {
	return map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}}
}

func userWith(parts ...any) any {
	return map[string]any{"role": "user", "content": parts}
}

func TestCountImagesCountsEveryMessage(t *testing.T) {
	msgs := []any{
		userWith(imgPart(dataURL), map[string]any{"type": "text", "text": "a"}),
		map[string]any{"role": "assistant", "content": "ok"},
		userWith(imgPart(dataURL), imgPart(dataURL)),
	}
	if got := CountImages(msgs); got != 3 {
		t.Fatalf("CountImages = %d, want 3", got)
	}
	// A string content is never an image.
	if got := CountImages([]any{map[string]any{"role": "user", "content": "plain"}}); got != 0 {
		t.Fatalf("plain text counted as %d images", got)
	}
}

func TestCountImagesReadsToolResultNesting(t *testing.T) {
	msgs := []any{
		map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": []any{
					imgPart(dataURL), map[string]any{"type": "text", "text": "x"},
				}},
			},
		},
	}
	if got := CountImages(msgs); got != 1 {
		t.Fatalf("nested tool_result image counted as %d", got)
	}
}

func TestCountImagesAcceptsAnthropicAndShortShapes(t *testing.T) {
	msgs := []any{
		// Anthropic source block, pre-conversion.
		userWith(map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": "AA"}}),
		// Shortened image_url string.
		userWith(map[string]any{"type": "image_url", "image_url": dataURL}),
		// Responses input_image.
		userWith(map[string]any{"type": "input_image", "image_url": dataURL}),
	}
	if got := CountImages(msgs); got != 3 {
		t.Fatalf("mixed spellings counted as %d, want 3", got)
	}
}

func TestTrimImagesKeepsTheNewestAndReportsTheDrops(t *testing.T) {
	// 12 turns x 1 image + the current turn: the upstream wants at most 8.
	var msgs []any
	for i := 0; i < 13; i++ {
		msgs = append(msgs, userWith(
			map[string]any{"type": "text", "text": "t"},
			imgPart(dataURL),
		))
	}
	dropped, kept := TrimImages(msgs, DefaultMaxRequestImages)
	if dropped != 5 || kept != 8 {
		t.Fatalf("dropped=%d kept=%d, want 5/8", dropped, kept)
	}
	if got := CountImages(msgs); got != 8 {
		t.Fatalf("after trim the body still carries %d images", got)
	}
	// The last (newest) message must keep its image.
	last := msgs[len(msgs)-1].(map[string]any)["content"].([]any)
	if last[1].(map[string]any)["type"] != "image_url" {
		t.Fatal("the newest image must survive the trim")
	}
	// The first (oldest) must be a text placeholder, not a hole.
	first := msgs[0].(map[string]any)["content"].([]any)
	if first[1].(map[string]any)["type"] != "text" {
		t.Fatalf("oldest image replaced with %v", first[1])
	}
	// Order and roles are untouched.
	if len(first) != 2 || first[0].(map[string]any)["text"] != "t" {
		t.Fatal("trim must not move the text parts")
	}
}

func TestTrimImagesIsANoOpUnderTheLimit(t *testing.T) {
	msgs := []any{userWith(imgPart(dataURL))}
	dropped, kept := TrimImages(msgs, DefaultMaxRequestImages)
	if dropped != 0 || kept != 1 {
		t.Fatalf("dropped=%d kept=%d", dropped, kept)
	}
	if _, isMap := msgs[0].(map[string]any)["content"].([]any)[0].(map[string]any); !isMap {
		t.Fatal("an under-limit body must not be rewritten")
	}
}

// The ceiling is per model, measured on a live key on 2026-11-29: large-4
// states 100, deepseek states 20, everything else states 8.
func TestMaxRequestImagesFollowsTheModel(t *testing.T) {
	cases := map[string]int{
		"mistral-small-latest":     8,
		"mistral-medium-latest":    8,
		"mistral-vibe-cli-latest":  8,
		"zai-glm-5-3-flash":        8,
		"unknown-model":            8,
		"deepseek-v4-1-flash-1017": 20,
		"deepseek-v4.1-flash":      20,
		"deepseek-flash":           20,
		"deepseek-something-new":   20,
		"mistral-large-4":          100,
		"mistral-large-2512":       100,
		"mistral-large-latest":     100,
		// No image input upstream: the cap stays at the default so the body is
		// forwarded untouched and the upstream refusal reaches the client.
		"zai-glm-5-3":      DefaultMaxRequestImages,
		"devstral-latest":  DefaultMaxRequestImages,
		"codestral-latest": DefaultMaxRequestImages,
	}
	for id, want := range cases {
		if got := MaxRequestImages(id); got != want {
			t.Fatalf("MaxRequestImages(%q) = %d, want %d", id, got, want)
		}
	}
}

func TestTrimKeepsTwentyForDeepSeek(t *testing.T) {
	var parts []any
	for i := 0; i < 25; i++ {
		parts = append(parts, imgPart(dataURL))
	}
	msgs := []any{userWith(parts...)}
	dropped, kept := TrimImages(msgs, MaxRequestImages("deepseek-v4-1-flash-1017"))
	if dropped != 5 || kept != 20 {
		t.Fatalf("dropped=%d kept=%d, want 5/20", dropped, kept)
	}
	if got := CountImages(msgs); got != 20 {
		t.Fatalf("after trim %d images remain", got)
	}
}

func TestPrepareBodyTrimsBeforeTheUpstreamRefuses(t *testing.T) {
	payload := jsonx.NewObj()
	payload.Set("model", "mistral-small-latest")
	parts := []any{map[string]any{"type": "text", "text": "t"}}
	for i := 0; i < 20; i++ {
		parts = append(parts, imgPart(dataURL))
	}
	payload.Set("messages", []any{userWith(parts...)})
	body, _, err := PrepareBody(payload, "mistral-small-latest", 0)
	if err != nil {
		t.Fatal(err)
	}
	// Count the wire body as a plain decoded document: a message the client
	// sent carries Go-map parts, so jsonx.UnmarshalObj alone would miss them.
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	msgs, _ := doc["messages"].([]any)
	if got := CountImages(msgs); got != DefaultMaxRequestImages {
		t.Fatalf("wire body carries %d images, want %d\n%s", got, DefaultMaxRequestImages, body)
	}
}

func TestPrepareBodyTrimsJSONXUnmarshaledDeepSeek25Images(t *testing.T) {
	// Reproduce exact HTTP ingress: jsonx.UnmarshalObj produces *jsonx.Obj for
	// every message, content block, nested tool_result block, and image_url.
	var msgs []map[string]any
	for i := 0; i < 20; i++ {
		msgs = append(msgs, map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "text", "text": "turn"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": dataURL}},
			},
		})
	}
	// Plus 5 nested tool_result images (total = 25 > DeepSeek's 20 ceiling).
	var nested []any
	for i := 0; i < 5; i++ {
		nested = append(nested, map[string]any{"type": "image_url", "image_url": map[string]any{"url": dataURL}})
	}
	msgs = append(msgs, map[string]any{
		"role": "user",
		"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "t-1", "content": nested},
		},
	})
	rawBytes, err := json.Marshal(map[string]any{
		"model":    "deepseek-v4.1-flash-1017",
		"messages": msgs,
	})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := jsonx.UnmarshalObj(rawBytes)
	if err != nil {
		t.Fatal(err)
	}
	origMsgs, _ := payload.Arr("messages")
	if got := CountImages(origMsgs); got != 25 {
		t.Fatalf("CountImages(*jsonx.Obj) = %d, want 25", got)
	}

	body, _, err := PrepareBody(payload, "deepseek-v4-1-flash-1017", 0)
	if err != nil {
		t.Fatalf("PrepareBody: %v", err)
	}
	// Caller's original payload must not be mutated.
	if got := CountImages(origMsgs); got != 25 {
		t.Fatalf("caller payload mutated: CountImages = %d, want 25", got)
	}

	outObj, err := jsonx.UnmarshalObj(body)
	if err != nil {
		t.Fatal(err)
	}
	outMsgs, _ := outObj.Arr("messages")
	if got := CountImages(outMsgs); got != ImageCapDeepSeek {
		t.Fatalf("trimmed wire body carries %d images, want %d", got, ImageCapDeepSeek)
	}
}
