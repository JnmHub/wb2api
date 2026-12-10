package openai

import (
	"encoding/base64"
	"fmt"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"wb2api/internal/jsonx"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream/custom"
)

func (h *Handler) targetRealm(r *http.Request, key *settings.APIKey) string {
	if explicit := requestRealm(r, key); explicit != "" {
		return explicit
	}
	if acc := PinnedFrom(r.Context()); acc != nil {
		return acc.Realm
	}
	return h.activeRealm()
}

// Normalize before protocol translation: once a file-only message has been
// flattened to an empty string its attachment type cannot be recovered.
func (h *Handler) openDesignAttachments(r *http.Request, key *settings.APIKey, payload *jsonx.Obj, field string) error {
	ch, ok := h.customChannel(h.targetRealm(r, key))
	if !ok || ch.PlatformType != custom.PlatformOpenDesign {
		return nil
	}
	items, _ := payload.Arr(field)
	for i, raw := range items {
		item, ok := raw.(*jsonx.Obj)
		if !ok {
			continue
		}
		path := fmt.Sprintf("%s[%d]", field, i)
		kind, _ := item.Str("type")
		if field == "input" && (kind == "input_file" || kind == "input_image") {
			// The Responses converter consumes attachments inside messages.
			msg := jsonx.NewObj()
			msg.Set("role", "user")
			msg.Set("content", []any{item})
			items[i] = msg
			item = msg
		}
		if err := normalizeAttachmentBlocks(item, "content", path); err != nil {
			return err
		}
		if kind == "function_call_output" || kind == "custom_tool_call_output" {
			if err := normalizeAttachmentBlocks(item, "output", path); err != nil {
				return err
			}
		}
	}
	return nil
}

func normalizeAttachmentBlocks(item *jsonx.Obj, field, path string) error {
	blocks, ok := item.Arr(field)
	if !ok {
		return nil
	}
	for i, raw := range blocks {
		block, ok := raw.(*jsonx.Obj)
		if !ok {
			continue
		}
		kind, _ := block.Str("type")
		var text string
		supported := false
		switch kind {
		case "input_file":
			data, _ := block.Str("file_data")
			header, encoded, found := strings.Cut(data, ",")
			if found && strings.HasPrefix(header, "data:") && strings.HasSuffix(header, ";base64") {
				text, supported = decodeTextAttachment(strings.TrimSuffix(strings.TrimPrefix(header, "data:"), ";base64"), encoded)
			} else if name, _ := block.Str("filename"); !found && strings.HasSuffix(strings.ToLower(name), ".txt") {
				text, supported = decodeTextAttachment("text/plain", data)
			}
		case "input_image":
			if jsonx.Truthy(block.Get("image_url")) || jsonx.Truthy(block.Get("url")) || jsonx.Truthy(block.Get("data")) {
				continue
			}
		case "document":
			source, ok := block.Obj("source")
			if ok {
				switch source.Get("type") {
				case "text":
					text, supported = source.Str("data")
					supported = supported && text != ""
				case "base64":
					media, _ := source.Str("media_type")
					data, _ := source.Str("data")
					text, supported = decodeTextAttachment(media, data)
				case "content":
					parts, _ := source.Arr("content")
					var buf strings.Builder
					supported = len(parts) > 0
					for _, v := range parts {
						p, ok := v.(*jsonx.Obj)
						if !ok || p.Get("type") != "text" {
							supported = false
							break
						}
						s, ok := p.Str("text")
						if !ok {
							supported = false
							break
						}
						buf.WriteString(s)
					}
					text = buf.String()
					supported = supported && text != ""
				}
			}
			if title, _ := block.Str("title"); title != "" {
				text = title + "\n" + text
			}
		case "image":
			if source, ok := block.Obj("source"); ok && (source.Get("type") == "base64" && jsonx.Truthy(source.Get("data")) || source.Get("type") == "url" && jsonx.Truthy(source.Get("url"))) {
				continue
			}
		case "tool_result":
			if err := normalizeAttachmentBlocks(block, "content", fmt.Sprintf("%s.%s[%d]", path, field, i)); err != nil {
				return err
			}
			continue
		default:
			continue
		}
		if !supported {
			return fmt.Errorf("%s.%s[%d]: unsupported %s attachment on OpenDesign; provide inline UTF-8 text or an image URL", path, field, i, kind)
		}
		part := jsonx.NewObj()
		part.Set("type", "text")
		part.Set("text", text)
		blocks[i] = part
	}
	return nil
}

func decodeTextAttachment(media, encoded string) (string, bool) {
	typ, params, err := mime.ParseMediaType(media)
	if err != nil || typ != "text/plain" || (params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
		return "", false
	}
	b, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(b) == 0 || !utf8.Valid(b) {
		return "", false
	}
	return string(b), true
}
