package settings

import (
	"encoding/json"
	"fmt"
	"strings"
)

// AnswerRetryRule is one scoped override for the "answer retry" behaviour: when
// an upstream answer is an apology instead of a deliverable, the gateway re-asks
// the same request at a higher temperature and keeps the best answer.
//
// A rule matches on the channel (realm) and on the model id (glob). Empty or
// "*" means "any". This mirrors PromptRule so the panel can offer the same two
// dropdowns operators already know.
type AnswerRetryRule struct {
	ID       string `json:"id"`
	Realm    string `json:"realm"`
	Model    string `json:"model"`
	Enabled  bool   `json:"enabled"`
	Attempts int    `json:"attempts"` // 0 = inherit the global attempt count
}

// AnswerRetryConfig is the whole feature's state: a global default plus scoped
// overrides. It is stored under "answer_retry_config" so it cannot collide with
// the flat boolean switches.
type AnswerRetryConfig struct {
	Enabled  bool              `json:"enabled"`
	Attempts int               `json:"attempts"`
	Rules    []AnswerRetryRule `json:"rules"`
}

// DefaultAnswerRetryAttempts is used when the operator leaves the count blank.
// It is the total number of upstream calls, not the number of retries.
const DefaultAnswerRetryAttempts = 8

// AnswerRetryConfig reads the stored configuration with defaults applied.
func (s *Store) AnswerRetryConfig() AnswerRetryConfig {
	cfg := AnswerRetryConfig{Attempts: DefaultAnswerRetryAttempts}
	raw, ok := s.View()["answer_retry_config"].(map[string]any)
	if !ok {
		return cfg
	}
	if v, ok := raw["enabled"].(bool); ok {
		cfg.Enabled = v
	}
	if v, ok := toInt(raw["attempts"]); ok && v > 0 {
		cfg.Attempts = clampAttempts(v)
	}
	if list, ok := raw["rules"].([]any); ok {
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			rule := AnswerRetryRule{
				ID:      strings.TrimSpace(truthyStr(m["id"])),
				Realm:   strings.TrimSpace(truthyStr(m["realm"])),
				Model:   strings.TrimSpace(truthyStr(m["model"])),
				Enabled: m["enabled"] == true,
			}
			if v, ok := toInt(m["attempts"]); ok {
				rule.Attempts = clampAttempts(v)
			}
			if rule.ID == "" {
				continue
			}
			cfg.Rules = append(cfg.Rules, rule)
		}
	}
	return cfg
}

// SetAnswerRetryConfig merges a partial patch into the stored configuration.
// Only the keys present in the patch change.
func (s *Store) SetAnswerRetryConfig(patch map[string]any) (AnswerRetryConfig, bool, error) {
	changed := false
	err := s.Update(func(d Doc) error {
		cur := AnswerRetryConfig{Attempts: DefaultAnswerRetryAttempts, Rules: []AnswerRetryRule{}}
		if raw, ok := d["answer_retry_config"].(map[string]any); ok {
			if v, ok := raw["enabled"].(bool); ok {
				cur.Enabled = v
			}
			if v, ok := toInt(raw["attempts"]); ok && v > 0 {
				cur.Attempts = clampAttempts(v)
			}
			if list, ok := raw["rules"].([]any); ok {
				for _, item := range list {
					if m, ok := item.(map[string]any); ok {
						r := AnswerRetryRule{
							ID: strings.TrimSpace(truthyStr(m["id"])), Realm: strings.TrimSpace(truthyStr(m["realm"])),
							Model: strings.TrimSpace(truthyStr(m["model"])), Enabled: m["enabled"] == true,
						}
						if v, ok := toInt(m["attempts"]); ok {
							r.Attempts = clampAttempts(v)
						}
						if r.ID != "" {
							cur.Rules = append(cur.Rules, r)
						}
					}
				}
			}
		}
		if v, ok := patch["enabled"].(bool); ok {
			cur.Enabled = v
		}
		if v, ok := toInt(patch["attempts"]); ok && v > 0 {
			cur.Attempts = clampAttempts(v)
		}
		if list, ok := patch["rules"].([]any); ok {
			rules := make([]AnswerRetryRule, 0, len(list))
			for i, item := range list {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				id := strings.TrimSpace(truthyStr(m["id"]))
				if id == "" {
					id = fmt.Sprintf("retry-%d", i+1)
				}
				realm := strings.TrimSpace(truthyStr(m["realm"]))
				if realm == "*" {
					realm = ""
				}
				model := strings.TrimSpace(truthyStr(m["model"]))
				if model == "*" {
					model = ""
				}
				r := AnswerRetryRule{ID: id, Realm: realm, Model: model, Enabled: m["enabled"] == true}
				if v, ok := toInt(m["attempts"]); ok {
					r.Attempts = clampAttempts(v)
				}
				rules = append(rules, r)
			}
			cur.Rules = rules
		}
		d["answer_retry_config"] = map[string]any{
			"enabled":  cur.Enabled,
			"attempts": cur.Attempts,
			"rules":    answerRetryRulesToDoc(cur.Rules),
		}
		changed = true
		return nil
	})
	if err != nil {
		return AnswerRetryConfig{}, false, err
	}
	return s.AnswerRetryConfig(), changed, nil
}

// Resolve answers "for this channel and model, should a refusal be re-asked,
// and how many calls are allowed". A model+channel rule outranks a channel-only
// rule, which outranks the global default. Later rules win ties so the panel's
// "last edit wins" behaviour is predictable.
func (c AnswerRetryConfig) Resolve(realm, model string) (bool, int) {
	enabled := c.Enabled
	attempts := c.Attempts
	if attempts <= 0 {
		attempts = DefaultAnswerRetryAttempts
	}
	bestRank := -1
	for _, r := range c.Rules {
		realmRank := 0
		switch {
		case r.Realm == "":
			realmRank = 1 // matches any channel
		case strings.EqualFold(r.Realm, realm):
			realmRank = 3
		default:
			continue
		}
		modelRank := 0
		switch {
		case r.Model == "":
			modelRank = 1
		case matchPromptModel(r.Model, model):
			modelRank = 2
		default:
			continue
		}
		rank := realmRank*10 + modelRank
		if rank < bestRank {
			continue
		}
		bestRank = rank
		enabled = r.Enabled
		if r.Attempts > 0 {
			attempts = r.Attempts
		}
	}
	return enabled, attempts
}

// RealmOfAPIKey maps a presented secret back to its channel. Empty when the key
// is unknown (auth disabled, or a guess).
func (s *Store) RealmOfAPIKey(secret string) string {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return ""
	}
	for _, k := range s.APIKeys(false) {
		if k.Key == secret {
			return k.Realm
		}
	}
	return ""
}

func answerRetryRulesToDoc(rules []AnswerRetryRule) []any {
	out := make([]any, 0, len(rules))
	for _, r := range rules {
		out = append(out, map[string]any{
			"id": r.ID, "realm": r.Realm, "model": r.Model, "enabled": r.Enabled, "attempts": r.Attempts,
		})
	}
	return out
}

func clampAttempts(n int) int {
	if n < 1 {
		return 1
	}
	if n > 10 {
		return 10
	}
	return n
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case json.Number:
		if out, err := n.Int64(); err == nil {
			return int(out), true
		}
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	case string:
		var out int
		if _, err := fmt.Sscanf(strings.TrimSpace(n), "%d", &out); err == nil {
			return out, true
		}
	}
	return 0, false
}
