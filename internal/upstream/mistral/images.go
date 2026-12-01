package mistral

import (
	"strings"

	"wb2api/internal/jsonx"
)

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
	if p := presetRef(id); p != nil && p.MaxRequestImages != 0 {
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
	return imageURLAny(part)
}

func imageURLAny(raw any) string {
	if raw == nil {
		return ""
	}
	iv, _ := objLookup(raw, "image_url")
	switch v := iv.(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			return v
		}
	case *jsonx.Obj:
		if v != nil {
			if url, _ := v.Str("url"); strings.TrimSpace(url) != "" {
				return url
			}
		}
	case map[string]any:
		if url, _ := v["url"].(string); strings.TrimSpace(url) != "" {
			return url
		}
	}
	if url, ok := objStr(raw, "url"); ok && strings.TrimSpace(url) != "" {
		return url
	}
	return ""
}

func isImagePart(raw any) bool {
	typ, ok := objStr(raw, "type")
	if !ok || !ImagePartTypes[typ] {
		return false
	}
	return imageURLAny(raw) != "" || typ != "image_url"
}

func objLookup(raw any, key string) (any, bool) {
	switch o := raw.(type) {
	case *jsonx.Obj:
		if o == nil {
			return nil, false
		}
		return o.Lookup(key)
	case map[string]any:
		if o == nil {
			return nil, false
		}
		v, ok := o[key]
		return v, ok
	default:
		return nil, false
	}
}

func objStr(raw any, key string) (string, bool) {
	v, ok := objLookup(raw, key)
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func objArr(raw any, key string) ([]any, bool) {
	v, ok := objLookup(raw, key)
	if !ok {
		return nil, false
	}
	arr, ok := v.([]any)
	return arr, ok
}

// CountImages walks a whole request body and counts every image part. It accepts
// both jsonx.UnmarshalObj (*jsonx.Obj) trees and Go map[string]any trees, and
// descends into nested tool_result content arrays because Mistral counts those
// against the same per-request image ceiling.
func CountImages(messages []any) int {
	n := 0
	for _, raw := range messages {
		if raw == nil {
			continue
		}
		if content, ok := objLookup(raw, "content"); ok {
			n += countInContent(content)
		}
		if fc, ok := objLookup(raw, "function_call"); ok && fc != nil {
			if args, ok := objLookup(fc, "arguments"); ok {
				n += countInContent(args)
			}
		}
	}
	return n
}

func countInContent(content any) int {
	switch t := content.(type) {
	case []any:
		n := 0
		for _, item := range t {
			if isImagePart(item) {
				n++
				continue
			}
			// A tool_result may nest a content array of its own.
			if inner, ok := objArr(item, "content"); ok {
				n += countInContent(inner)
			}
		}
		return n
	case *jsonx.Obj, map[string]any:
		if isImagePart(t) {
			return 1
		}
		if inner, ok := objArr(t, "content"); ok {
			return countInContent(inner)
		}
	}
	return 0
}

const omittedImagePlaceholder = "[image omitted: request exceeded the channel's per-request image limit]"

type imageSlot struct {
	msg    int
	part   int
	nested int // -1 for direct msg.content[part], >= 0 for msg.content[part].content[nested]
}

func collectImageSlots(messages []any) []imageSlot {
	var slots []imageSlot
	for mi, raw := range messages {
		parts, ok := objArr(raw, "content")
		if !ok {
			continue
		}
		for pi, item := range parts {
			if isImagePart(item) {
				slots = append(slots, imageSlot{msg: mi, part: pi, nested: -1})
				continue
			}
			if inner, ok := objArr(item, "content"); ok {
				for ni, sub := range inner {
					if isImagePart(sub) {
						slots = append(slots, imageSlot{msg: mi, part: pi, nested: ni})
					}
				}
			}
		}
	}
	return slots
}

func placeholderLike(sample any) any {
	if _, ok := sample.(*jsonx.Obj); ok {
		ph := jsonx.NewObj()
		ph.Set("type", "text")
		ph.Set("text", omittedImagePlaceholder)
		return ph
	}
	return map[string]any{"type": "text", "text": omittedImagePlaceholder}
}

// TrimImages drops the OLDEST images in-place until the request fits the model's
// ceiling, and reports what it removed. Supports both *jsonx.Obj (from
// jsonx.UnmarshalObj) and map[string]any, including images nested inside
// tool_result content arrays.
func TrimImages(messages []any, limit int) (dropped int, kept int) {
	trimmed, dropped, kept := TrimImagesCopy(messages, limit)
	if dropped > 0 {
		copy(messages, trimmed)
	}
	return dropped, kept
}

// TrimImagesCopy drops the OLDEST images until the request fits the model's
// ceiling, copying modified slices/objects on write so the caller's original
// payload is never mutated.
func TrimImagesCopy(messages []any, limit int) (out []any, dropped int, kept int) {
	if limit <= 0 {
		// Includes the "model has no image input" case (ImageCapNone < 0):
		// the default budget applies and the upstream refusal is the answer.
		limit = DefaultMaxRequestImages
	}
	slots := collectImageSlots(messages)
	total := len(slots)
	if total <= limit {
		return messages, 0, total
	}
	dropCount := total - limit
	// Group drops by message -> part -> nested indices.
	type partDrops struct {
		direct bool
		nested map[int]bool
	}
	byMsg := map[int]map[int]*partDrops{}
	for i := 0; i < dropCount; i++ {
		s := slots[i]
		pm := byMsg[s.msg]
		if pm == nil {
			pm = map[int]*partDrops{}
			byMsg[s.msg] = pm
		}
		pd := pm[s.part]
		if pd == nil {
			pd = &partDrops{}
			pm[s.part] = pd
		}
		if s.nested < 0 {
			pd.direct = true
		} else {
			if pd.nested == nil {
				pd.nested = map[int]bool{}
			}
			pd.nested[s.nested] = true
		}
	}

	out = make([]any, len(messages))
	copy(out, messages)
	for mi, pm := range byMsg {
		parts, ok := objArr(out[mi], "content")
		if !ok {
			continue
		}
		newParts := make([]any, len(parts))
		copy(newParts, parts)
		for pi, pd := range pm {
			if pi >= len(newParts) {
				continue
			}
			if pd.direct {
				newParts[pi] = placeholderLike(newParts[pi])
				dropped++
				continue
			}
			if len(pd.nested) > 0 {
				inner, ok := objArr(newParts[pi], "content")
				if !ok {
					continue
				}
				newInner := make([]any, len(inner))
				copy(newInner, inner)
				for ni := range pd.nested {
					if ni < len(newInner) {
						newInner[ni] = placeholderLike(newInner[ni])
						dropped++
					}
				}
				newParts[pi] = setObjFieldCopy(newParts[pi], "content", newInner)
			}
		}
		out[mi] = setObjFieldCopy(out[mi], "content", newParts)
	}
	return out, dropped, total - dropped
}

func setObjFieldCopy(raw any, key string, val any) any {
	switch o := raw.(type) {
	case *jsonx.Obj:
		if o == nil {
			return raw
		}
		c := o.Clone()
		c.Set(key, val)
		return c
	case map[string]any:
		if o == nil {
			return raw
		}
		c := cloneMap(o)
		c[key] = val
		return c
	default:
		return raw
	}
}
