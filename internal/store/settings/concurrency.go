package settings

import (
	"fmt"
	"strings"

	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
)

const (
	channelInflightKey = "channel_inflight"
	maxInflightLimit   = 10000
)

func parseChannelInflight(d Doc) map[string]int {
	raw, ok := d[channelInflightKey].(map[string]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make(map[string]int, len(raw))
	for k, v := range raw {
		if v == nil {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(k))
		if name == "" {
			continue
		}
		n := intOf(v)
		if n < 0 {
			n = 0
		}
		if n > maxInflightLimit {
			n = maxInflightLimit
		}
		out[name] = n
	}
	return out
}

// ChannelInflight returns explicitly configured per-channel concurrency caps
// (keyed by channel id or "global"). Absence means "use built-in / channel default";
// an explicit 0 means unlimited for that scope.
func (s *Store) ChannelInflight() map[string]int {
	if s == nil {
		return map[string]int{}
	}
	m := s.refresh().channelInflight
	out := make(map[string]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// EffectiveGlobalInflight returns the global per-account concurrency ceiling,
// preferring the settings override over the CLI/env fallback.
func (s *Store) EffectiveGlobalInflight(fallback int) int {
	if s != nil {
		if v, ok := s.refresh().channelInflight["global"]; ok {
			return v
		}
	}
	if fallback < 0 {
		return 0
	}
	return fallback
}

// EffectiveChannelInflight resolves the effective per-account concurrency cap
// for one channel (O(1) lock-free cached lookup).
//
// Precedence:
//  1. Explicit channel_inflight[realm] in settings (0 = unlimited)
//  2. Custom channel's DefaultInflight (when > 0)
//  3. Built-in channel ceiling narrowed by the global ceiling (realm.InflightFor)
func (s *Store) EffectiveChannelInflight(r string, fallbackGlobal int) int {
	r = strings.ToLower(strings.TrimSpace(r))
	if s != nil {
		snap := s.refresh()
		global := fallbackGlobal
		if global < 0 {
			global = 0
		}
		if gv, ok := snap.channelInflight["global"]; ok {
			global = gv
		}
		if v, ok := snap.channelInflight[r]; ok {
			return capACPInflight(r, v)
		}
		if ch, ok := snap.customByID[r]; ok {
			if ch.DefaultInflight > 0 {
				return ch.DefaultInflight
			}
			return global
		}
		return realm.InflightFor(r, global)
	}
	if fallbackGlobal < 0 {
		fallbackGlobal = 0
	}
	return realm.InflightFor(r, fallbackGlobal)
}

// EffectiveAccountInflight resolves the concurrency cap for one account:
// per-account MaxInflight (> 0) overrides its channel default.
func (s *Store) EffectiveAccountInflight(rec *accounts.Record, fallbackGlobal int) int {
	if rec == nil {
		return s.EffectiveGlobalInflight(fallbackGlobal)
	}
	if rec.MaxInflight > 0 {
		return capACPInflight(rec.Realm, rec.MaxInflight)
	}
	return s.EffectiveChannelInflight(rec.Realm, fallbackGlobal)
}

func capACPInflight(r string, n int) int {
	if r == realm.MistralVibe {
		if limit := realm.MistralVibeInflight(); n <= 0 || n > limit {
			return limit
		}
	}
	return n
}

// BuiltInDefaultInflight reports the shipped default per-account limit for a
// channel (before settings overrides).
func BuiltInDefaultInflight(r string, fallbackGlobal int) int {
	switch strings.ToLower(strings.TrimSpace(r)) {
	case "global":
		if fallbackGlobal < 0 {
			return 0
		}
		return fallbackGlobal
	case realm.CodeArts:
		return realm.CodeArtsInflight()
	case realm.Raccoon:
		return realm.RaccoonInflight()
	case realm.Mistral:
		return realm.MistralInflight()
	case realm.GoogleAIPlan:
		return realm.GoogleAIPlanInflight()
	case realm.MistralVibe:
		return realm.MistralVibeInflight()
	default:
		if c, ok := realm.CustomChannel(r); ok {
			return c.DefaultInflight
		}
		return 0
	}
}

// SetChannelInflight updates or clears (when value == nil) concurrency caps
// for "global" or any valid channel id.
func (s *Store) SetChannelInflight(patch map[string]*int) (map[string]int, error) {
	for k, v := range patch {
		name := strings.ToLower(strings.TrimSpace(k))
		if name != "global" && !realm.Valid(name) {
			return nil, fmt.Errorf("unknown channel for concurrency limit: %s", k)
		}
		if v != nil && (*v < 0 || *v > maxInflightLimit) {
			return nil, fmt.Errorf("concurrency limit for %s must be between 0 and %d", name, maxInflightLimit)
		}
	}
	var out map[string]int
	err := s.Update(func(d Doc) error {
		cur := map[string]any{}
		if raw, ok := d[channelInflightKey].(map[string]any); ok {
			for k, v := range raw {
				if v != nil {
					cur[strings.ToLower(strings.TrimSpace(k))] = intOf(v)
				}
			}
		}
		for k, v := range patch {
			name := strings.ToLower(strings.TrimSpace(k))
			if v == nil {
				delete(cur, name)
			} else {
				cur[name] = *v
			}
		}
		if len(cur) == 0 {
			delete(d, channelInflightKey)
		} else {
			d[channelInflightKey] = cur
		}
		out = make(map[string]int, len(cur))
		for k, v := range cur {
			out[k] = intOf(v)
		}
		return nil
	})
	return out, err
}
