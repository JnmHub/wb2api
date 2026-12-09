package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"sort"
	"strings"

	"wb2api/internal/realm"
)

const customChannelsKey = "custom_channels"

const openDesignID = "opendesign"
const openDesignRemovedKey = "opendesign_preset_removed"

// CustomChannelModel describes one model advertised by a custom channel.
type CustomChannelModel struct {
	ID            string `json:"id"`
	Name          string `json:"name,omitempty"`
	OwnedBy       string `json:"owned_by,omitempty"`
	ContextWindow int64  `json:"context_length,omitempty"`
	InputBudget   int64  `json:"input_budget,omitempty"`
	MaxOutput     int64  `json:"max_output_tokens,omitempty"`
	Vision        bool   `json:"supports_vision,omitempty"`
}

// CustomChannel is a user-defined OpenAI-compatible (URL + API key) channel.
type CustomChannel struct {
	ID               string               `json:"id"`
	Name             string               `json:"name"`
	Enabled          bool                 `json:"enabled"`
	// PlatformType controls how balance queries probe the upstream:
	// "auto" (default, probes sub2api / newapi / OpenAI billing / generic),
	// "sub2api" (Wei-Shaw/sub2api /v1/usage), or
	// "newapi" (QuantumNous/new-api /api/usage/token + dashboard/billing), or
	// "opendesign" (inference keys cannot read the control-plane wallet).
	PlatformType     string               `json:"platform_type,omitempty"`
	DefaultBaseURL   string               `json:"default_base_url,omitempty"`
	DefaultInflight  int                  `json:"default_inflight"`
	MaxRequestImages int                  `json:"max_request_images"`
	// ModelMaxImages overrides MaxRequestImages per model (exact case-insensitive
	// or glob pattern such as "gpt-4*"). Value > 0 caps to N images; -1 means
	// explicitly unlimited even when MaxRequestImages > 0; 0/absent inherits.
	ModelMaxImages   map[string]int       `json:"model_max_images,omitempty"`
	Headers          map[string]string    `json:"headers,omitempty"`
	Models           []CustomChannelModel `json:"models,omitempty"`
	ModelsFetchedAt  int64                `json:"models_fetched_at,omitempty"`
	Note             string               `json:"note,omitempty"`
}

// MaxImagesFor returns the effective per-request image ceiling for one model on
// this custom channel (0 = unlimited). Per-model limits take precedence over
// the channel default: exact match > longest glob match > MaxRequestImages.
func (c CustomChannel) MaxImagesFor(model string) int {
	m := strings.ToLower(strings.TrimSpace(model))
	if m != "" && len(c.ModelMaxImages) > 0 {
		// 1. Exact case-insensitive match.
		for k, v := range c.ModelMaxImages {
			if strings.ToLower(strings.TrimSpace(k)) == m {
				if v < 0 {
					return 0
				}
				if v > 0 {
					return v
				}
			}
		}
		// 2. Glob match (longest pattern wins for deterministic specificity).
		bestLen := -1
		bestVal := 0
		for k, v := range c.ModelMaxImages {
			pat := strings.ToLower(strings.TrimSpace(k))
			if pat == "" || !strings.ContainsAny(pat, "*?[") {
				continue
			}
			if ok, err := path.Match(pat, m); err == nil && ok {
				if len(pat) > bestLen {
					bestLen = len(pat)
					bestVal = v
				}
			}
		}
		if bestLen >= 0 {
			if bestVal < 0 {
				return 0
			}
			if bestVal > 0 {
				return bestVal
			}
		}
	}
	if c.MaxRequestImages > 0 {
		return c.MaxRequestImages
	}
	return 0
}

func parseCustomChannels(d Doc) []CustomChannel {
	var list []CustomChannel
	if raw := d[customChannelsKey]; raw != nil {
		b, err := json.Marshal(raw)
		if err != nil || json.Unmarshal(b, &list) != nil {
			return nil
		}
	}
	out := make([]CustomChannel, 0, len(list))
	seen := map[string]bool{}
	for _, c := range list {
		c = normalizeCustomChannel(c)
		if !realm.ValidCustomID(c.ID) || seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		out = append(out, c)
	}
	// A shipped URL + key channel can be edited or removed like other custom
	// channels. Never override an operator's existing definition of the ID.
	if removed, _ := d[openDesignRemovedKey].(bool); !removed && !seen[openDesignID] {
		out = append(out, CustomChannel{ID: openDesignID, Name: "OpenDesign", Enabled: true,
			PlatformType: openDesignID, DefaultBaseURL: "https://amr-link.open-design.ai/v1", MaxRequestImages: 8})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func normalizeCustomChannel(c CustomChannel) CustomChannel {
	c.ID = strings.ToLower(strings.TrimSpace(c.ID))
	c.Name = strings.TrimSpace(c.Name)
	if c.Name == "" {
		c.Name = c.ID
	}
	switch strings.ToLower(strings.TrimSpace(c.PlatformType)) {
	case "", "auto":
		c.PlatformType = "auto"
	case "sub2api", "sub-2-api":
		c.PlatformType = "sub2api"
	case "newapi", "new-api", "oneapi", "one-api":
		c.PlatformType = "newapi"
	default:
		c.PlatformType = strings.ToLower(strings.TrimSpace(c.PlatformType))
	}
	c.DefaultBaseURL = strings.TrimRight(strings.TrimSpace(c.DefaultBaseURL), "/")
	if c.DefaultInflight < 0 {
		c.DefaultInflight = 0
	}
	if c.DefaultInflight > maxInflightLimit {
		c.DefaultInflight = maxInflightLimit
	}
	if c.MaxRequestImages < 0 {
		c.MaxRequestImages = 0
	}
	if c.MaxRequestImages > 1000 {
		c.MaxRequestImages = 1000
	}
	if len(c.ModelMaxImages) > 0 {
		clean := make(map[string]int, len(c.ModelMaxImages))
		for k, v := range c.ModelMaxImages {
			mk := strings.TrimSpace(k)
			if mk == "" || v == 0 {
				continue
			}
			if v < -1 {
				v = -1
			}
			if v > 1000 {
				v = 1000
			}
			clean[mk] = v
		}
		if len(clean) > 0 {
			c.ModelMaxImages = clean
		} else {
			c.ModelMaxImages = nil
		}
	} else {
		c.ModelMaxImages = nil
	}
	c.Note = strings.TrimSpace(c.Note)
	if len(c.Headers) > 0 {
		clean := make(map[string]string, len(c.Headers))
		for k, v := range c.Headers {
			k = strings.TrimSpace(k)
			if k == "" {
				continue
			}
			clean[k] = strings.TrimSpace(v)
		}
		if len(clean) > 0 {
			c.Headers = clean
		} else {
			c.Headers = nil
		}
	} else {
		c.Headers = nil
	}
	if len(c.Models) > 0 {
		seen := map[string]bool{}
		models := make([]CustomChannelModel, 0, len(c.Models))
		for _, m := range c.Models {
			m.ID = strings.TrimSpace(m.ID)
			if m.ID == "" || seen[strings.ToLower(m.ID)] {
				continue
			}
			seen[strings.ToLower(m.ID)] = true
			m.Name = strings.TrimSpace(m.Name)
			if m.Name == "" {
				m.Name = m.ID
			}
			m.OwnedBy = strings.TrimSpace(m.OwnedBy)
			models = append(models, m)
		}
		c.Models = models
	} else {
		c.Models = nil
	}
	return c
}

func validateCustomChannel(c CustomChannel) error {
	if !realm.ValidCustomID(c.ID) {
		return errors.New("渠道 ID 需为 2-32 位小写字母、数字、- 或 _，且不能与内置渠道重名")
	}
	if strings.TrimSpace(c.Name) == "" {
		return errors.New("渠道名称不能为空")
	}
	switch c.PlatformType {
	case "", "auto", "sub2api", "newapi", openDesignID:
	default:
		return fmt.Errorf("不支持的平台类型 %q（可选 auto / sub2api / newapi / opendesign）", c.PlatformType)
	}
	if c.DefaultBaseURL != "" {
		u, err := url.Parse(c.DefaultBaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("默认 Base URL 必须是合法的 http(s) 地址")
		}
	}
	if c.DefaultInflight < 0 || c.DefaultInflight > maxInflightLimit {
		return fmt.Errorf("默认并发限制必须在 0 到 %d 之间", maxInflightLimit)
	}
	if c.MaxRequestImages < 0 || c.MaxRequestImages > 1000 {
		return errors.New("最大图片数量必须在 0 到 1000 之间")
	}
	for mk, mv := range c.ModelMaxImages {
		if mv < -1 || mv > 1000 {
			return fmt.Errorf("模型 %q 的最大图片数量必须在 -1 到 1000 之间", mk)
		}
	}
	for k := range c.Headers {
		if strings.ContainsAny(k, "\r\n:") {
			return fmt.Errorf("请求头名称 %q 无效", k)
		}
	}
	return nil
}

func syncRealmRegistryFromDoc(d Doc) {
	if _, has := d[customChannelsKey]; !has {
		return
	}
	list := parseCustomChannels(d)
	infos := make([]realm.CustomInfo, 0, len(list))
	for _, c := range list {
		infos = append(infos, realm.CustomInfo{
			ID:              c.ID,
			Name:            c.Name,
			DefaultBaseURL:  c.DefaultBaseURL,
			DefaultInflight: c.DefaultInflight,
		})
	}
	realm.SetCustomChannels(infos)
}

// SyncCustomChannels pushes this store's custom channels into the realm registry.
func (s *Store) SyncCustomChannels() {
	if s == nil {
		return
	}
	list := s.CustomChannels()
	infos := make([]realm.CustomInfo, 0, len(list))
	for _, c := range list {
		infos = append(infos, realm.CustomInfo{
			ID:              c.ID,
			Name:            c.Name,
			DefaultBaseURL:  c.DefaultBaseURL,
			DefaultInflight: c.DefaultInflight,
		})
	}
	realm.SetCustomChannels(infos)
}

// CustomChannels returns all configured custom channels sorted by ID.
func (s *Store) CustomChannels() []CustomChannel {
	if s == nil {
		return nil
	}
	snap := s.refresh()
	if len(snap.customChannels) == 0 {
		return nil
	}
	out := make([]CustomChannel, len(snap.customChannels))
	copy(out, snap.customChannels)
	return out
}

// CustomChannel returns one custom channel by ID (O(1) lock-free cached lookup).
func (s *Store) CustomChannel(id string) (CustomChannel, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	if id == "" || s == nil {
		return CustomChannel{}, false
	}
	snap := s.refresh()
	c, ok := snap.customByID[id]
	return c, ok
}

// SetCustomChannelModelMaxImages sets (maxImages > 0 or -1) or clears (0) the
// per-model maximum request image limit on one custom channel.
func (s *Store) SetCustomChannelModelMaxImages(channelID, model string, maxImages int) (CustomChannel, error) {
	chID := strings.ToLower(strings.TrimSpace(channelID))
	model = strings.TrimSpace(model)
	if chID == "" || model == "" {
		return CustomChannel{}, errors.New("channel id and model are required")
	}
	if maxImages < -1 || maxImages > 1000 {
		return CustomChannel{}, errors.New("最大图片数量必须在 -1 到 1000 之间（0=继承渠道默认，-1=不限）")
	}
	var saved CustomChannel
	err := s.Update(func(d Doc) error {
		list := parseCustomChannels(d)
		found := false
		for i, cur := range list {
			if cur.ID == chID {
				nextMap := make(map[string]int, len(cur.ModelMaxImages)+1)
				for k, v := range cur.ModelMaxImages {
					if !strings.EqualFold(strings.TrimSpace(k), model) {
						nextMap[k] = v
					}
				}
				if maxImages != 0 {
					nextMap[model] = maxImages
				}
				cur.ModelMaxImages = nextMap
				cur = normalizeCustomChannel(cur)
				list[i] = cur
				saved = cur
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("未找到自定义渠道 %q", chID)
		}
		return writeCustomChannelsDoc(d, list)
	})
	if err != nil {
		return CustomChannel{}, err
	}
	s.SyncCustomChannels()
	return saved, nil
}

// SaveCustomChannel creates or updates one custom channel. Existing discovered
// models are preserved when Models is nil and preserveModels is true.
func (s *Store) SaveCustomChannel(in CustomChannel, preserveModels bool) (CustomChannel, error) {
	c := normalizeCustomChannel(in)
	if err := validateCustomChannel(c); err != nil {
		return CustomChannel{}, err
	}
	var saved CustomChannel
	err := s.Update(func(d Doc) error {
		list := parseCustomChannels(d)
		found := false
		for i, cur := range list {
			if cur.ID == c.ID {
				if preserveModels && c.Models == nil {
					c.Models = cur.Models
					c.ModelsFetchedAt = cur.ModelsFetchedAt
				}
				if in.ModelMaxImages == nil && c.ModelMaxImages == nil {
					c.ModelMaxImages = cur.ModelMaxImages
				}
				list[i] = c
				found = true
				break
			}
		}
		if !found {
			list = append(list, c)
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
		if err := writeCustomChannelsDoc(d, list); err != nil {
			return err
		}
		saved = c
		return nil
	})
	if err != nil {
		return CustomChannel{}, err
	}
	s.SyncCustomChannels()
	return saved, nil
}

// UpdateCustomChannelModels replaces the unified model catalogue of one custom channel.
func (s *Store) UpdateCustomChannelModels(id string, models []CustomChannelModel, fetchedAt int64) (CustomChannel, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	var saved CustomChannel
	err := s.Update(func(d Doc) error {
		list := parseCustomChannels(d)
		found := false
		for i, cur := range list {
			if cur.ID == id {
				cur.Models = models
				cur.ModelsFetchedAt = fetchedAt
				cur = normalizeCustomChannel(cur)
				list[i] = cur
				saved = cur
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("未找到自定义渠道 %q", id)
		}
		return writeCustomChannelsDoc(d, list)
	})
	if err != nil {
		return CustomChannel{}, err
	}
	s.SyncCustomChannels()
	return saved, nil
}

// DeleteCustomChannel removes one custom channel definition from settings.
func (s *Store) DeleteCustomChannel(id string) error {
	id = strings.ToLower(strings.TrimSpace(id))
	err := s.Update(func(d Doc) error {
		list := parseCustomChannels(d)
		next := make([]CustomChannel, 0, len(list))
		found := false
		for _, cur := range list {
			if cur.ID == id {
				found = true
				continue
			}
			next = append(next, cur)
		}
		if !found {
			return fmt.Errorf("未找到自定义渠道 %q", id)
		}
		if err := writeCustomChannelsDoc(d, next); err != nil {
			return err
		}
		if id == openDesignID {
			d[openDesignRemovedKey] = true
		}
		// Clean up channel-specific concurrency override if present.
		if ci, ok := d[channelInflightKey].(map[string]any); ok {
			delete(ci, id)
			if len(ci) == 0 {
				delete(d, channelInflightKey)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.SyncCustomChannels()
	return nil
}

func writeCustomChannelsDoc(d Doc, list []CustomChannel) error {
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	var out []any
	if err := json.Unmarshal(b, &out); err != nil {
		return err
	}
	d[customChannelsKey] = out
	return nil
}
