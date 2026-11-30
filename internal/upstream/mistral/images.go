package mistral

import "strings"

// Images is what the upstream refuses before it ever looks at a prompt:
// "Total number of images exceeds the maximum allowed of 8." (HTTP 400, code
// 3051, measured 2026-11-29). The count is per REQUEST and covers every image
// in every message -- history included -- so it is not something max_tokens,
// streaming or a model change can work around.
//
// Measured boundaries (live key, 2026-11-29):
//
//	8  images in one message              -> 200
//	9  images in one message              -> 400 3051
//	8  + 1 split over two messages        -> 400 3051
//	12 history turns x 1 image + 1 new    -> 400 3051
//	8  images + a 9th in a second message -> 400 3051
//
// A data: URL counts exactly like an https URL (both were probed), so there is
// no cheap way to inflate the budget by inlining the bytes.

// DefaultMaxRequestImages is the ceiling every model without an override
// accepts.
const DefaultMaxRequestImages = 8

// The ceiling is NOT one number across the catalogue. Measured on a live key
// on 2026-11-29 by pushing each model past its limit and reading the refusal
// ("Total number of images exceeds the maximum allowed of N"):
//
//	mistral-large-4               -> 100  (and 100 images really do pass)
//	deepseek-v4-1-flash-1017      ->  20  (20 pass, 21 refused)
//	everything else with images   ->   8
//	zai-glm-5-3 / devstral / codestral -> image input not enabled at all
//
// So the budget must follow the model, not a global constant: trimming a
// deepseek or large-4 request down to 8 throws away images the upstream would
// have accepted.
const (
	ImageCapDefault  = DefaultMaxRequestImages
	ImageCapDeepSeek = 20
	ImageCapLarge    = 100
	// ImageCapNone marks a model whose upstream answers "Image input is not
	// enabled for this model". The client-side cap then stays at the default
	// and the refusal is classified, never silently trimmed to zero.
	ImageCapNone = -1
)

// ImagePartTypes are the content-part spellings that carry one image in an
// OpenAI-shaped message. Anthropic and Responses inputs are converted to
// "image_url" before they reach this channel, but the readers below accept the
// original spellings too so a converted-then-inspected body cannot slip past.
var ImagePartTypes = map[string]bool{
	"image_url":   true,
	"image":       true,
	"input_image": true,
}

// MaxRequestImages returns the per-request image ceiling for one model.
//
// Precedence: explicit preset override -> known id prefix -> default. A
// negative override means "this model has no image input"; the delivered
// request is then left alone and the upstream refusal is what the client
// sees, because trimming to 0 would silently delete the user's attachments.
func MaxRequestImages(id string) int {
	if p := Preset(id); p != nil && p.MaxRequestImages != 0 {
		if p.MaxRequestImages < 0 {
			return DefaultMaxRequestImages
		}
		return p.MaxRequestImages
	}
	lower := strings.ToLower(id)
	switch {
	case strings.HasPrefix(lower, "deepseek"):
		return ImageCapDeepSeek
	case strings.HasPrefix(lower, "mistral-large"):
		return ImageCapLarge
	case strings.HasPrefix(lower, "zai-glm"), strings.HasPrefix(lower, "devstral"), strings.HasPrefix(lower, "codestral"):
		return DefaultMaxRequestImages
	}
	if n := CompleteModel(id).MaxRequestImages; n > 0 {
		return n
	}
	return DefaultMaxRequestImages
}

// ImageURL reads the image reference out of one content part, accepting the
// three shapes an OpenAI client may send:
//
//	{"type":"image_url","image_url":{"url":"..."}}   (OpenAI)
//	{"type":"image_url","image_url":"..."}            (shortened)
//	{"type":"image","source":{...}}                   (Anthropic, pre-conversion)
func ImageURL(part map[string]any) string {
	if part == nil {
		return ""
	}
	switch v := part["image_url"].(type) {
	case string:
		return v
	case map[string]any:
		if url, _ := v["url"].(string); url != "" {
			return url
		}
	}
	if url, _ := part["url"].(string); url != "" {
		return url
	}
	return ""
}

// CountImages walks a whole request body and counts every image part. It reads
// messages/content/tool results, because a converter may tee an image into a
// tool result block and the upstream still counts it.
func CountImages(messages []any) int {
	n := 0
	for _, raw := range messages {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		n += countInContent(msg["content"])
		// A tool result may carry its own content array; countInContent already
		// descends into it, so nothing extra is needed here. Measured: a
		// conversation with 10 screenshot tool results is refused exactly like
		// 10 inline images, while 6 such results pass -- tool images share the
		// same per-request budget.
		if fc, ok := msg["function_call"].(map[string]any); ok {
			n += countInContent(fc["arguments"])
		}
	}
	return n
}

func countInContent(content any) int {
	switch t := content.(type) {
	case []any:
		n := 0
		for _, item := range t {
			part, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if typ, _ := part["type"].(string); ImagePartTypes[typ] {
				if ImageURL(part) != "" || typ != "image_url" {
					n++
					continue
				}
			}
			// A tool_result may nest a content array of its own.
			if inner, ok := part["content"].([]any); ok {
				n += countInContent(inner)
			}
		}
		return n
	case map[string]any:
		if typ, _ := t["type"].(string); ImagePartTypes[typ] {
			if ImageURL(t) != "" {
				return 1
			}
		}
		if inner, ok := t["content"].([]any); ok {
			return countInContent(inner)
		}
	}
	return 0
}

// TrimImages drops the OLDEST images until the request fits the model's
// ceiling, and reports what it removed. Only content parts move: text, roles,
// tool calls and tool results keep their order, and a message whose content
// array becomes empty is left with a single text placeholder so the upstream
// never sees a zero-part message.
//
// This is deliberately a trim, not a rejection: the upstream fails the whole
// turn otherwise, and a long conversation that accumulated screenshots is the
// normal case, not abuse. It returns the number of images dropped.
func TrimImages(messages []any, limit int) (dropped int, kept int) {
	if limit <= 0 {
		// Includes the "model has no image input" case (ImageCapNone < 0):
		// the default budget applies and the upstream refusal is the answer.
		limit = DefaultMaxRequestImages
	}
	total := CountImages(messages)
	if total <= limit {
		return 0, total
	}
	// Collect the image slots newest-first: we must keep the newest ones
	// because they describe the turn being asked about.
	type slot struct{ msg, part int }
	var slots []slot
	for mi, raw := range messages {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		parts, ok := msg["content"].([]any)
		if !ok {
			continue
		}
		for pi, item := range parts {
			part, ok := item.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := part["type"].(string)
			if ImagePartTypes[typ] && (ImageURL(part) != "" || typ != "image_url") {
				slots = append(slots, slot{mi, pi})
			}
		}
	}
	// Keep the last `limit` slots, drop the rest, oldest first.
	dropCount := len(slots) - limit
	for i := 0; i < dropCount; i++ {
		s := slots[i]
		msg, ok := messages[s.msg].(map[string]any)
		if !ok {
			continue
		}
		parts, ok := msg["content"].([]any)
		if !ok || s.part >= len(parts) {
			continue
		}
		parts[s.part] = map[string]any{"type": "text", "text": "[image omitted: request exceeded the channel's per-request image limit]"}
		msg["content"] = parts
		dropped++
	}
	return dropped, limit
}
