package settings

import (
	"fmt"
	"regexp"
	"strings"
	"sync"

	"wb2api/internal/realm"
)

// APIKey is one client API key entry.
type APIKey struct {
	ID       string
	Name     string
	Key      string
	Realm    string // empty means any configured realm
	Models   []string
	Accounts []string // account UID patterns; empty = every account
	// MistralScope pins this key to one mistral budget ("vibe" | "studio");
	// empty means the channel's own routing order decides (see
	// internal/pool.EligibleScopes).
	MistralScope     string
	ConcurrencyLimit int
	TPSLimit         float64 // -1 = off, 0 = follow global, >0 = per-key cap
	Enabled           bool
	Debug             bool // capture full request/upstream response in debug log ring
	CreatedAt         string
	DeletedAt         string
	// BoundRealmMissing carries the original realm name when a key was bound to
	// a custom channel that has since been removed; the gateway refuses such a
	// key with 403 instead of silently widening it to an unbound key.
	BoundRealmMissing string
}

const raccoonKeyField = "raccoon_key"

// mistralScopeField pins an API key to one mistral budget.
const mistralScopeField = "mistral_scope"

// mistralScopeOfKey reads the stored pin, refusing anything it does not know:
// an unknown value would silently unlock the other budget.
func mistralScopeOfKey(m map[string]any) string {
	switch v := strings.ToLower(strings.TrimSpace(truthyStr(m[mistralScopeField]))); v {
	case "vibe", "studio":
		return v
	}
	return ""
}

func storedKeyRealm(m map[string]any) string {
	return strings.ToLower(strings.TrimSpace(truthyStr(m["realm"])))
}

func storedKeySecret(m map[string]any) string {
	if storedKeyRealm(m) == realm.Raccoon {
		if value, ok := m[raccoonKeyField]; ok {
			return strings.TrimSpace(truthyStr(value))
		}
	}
	return strings.TrimSpace(truthyStr(m["key"]))
}

func setStoredKeySecret(m map[string]any, secret string) {
	if storedKeyRealm(m) == realm.Raccoon {
		// Older binaries treat an unknown realm as unbound. Keeping the
		// secret outside their key field makes this row unusable on rollback.
		m["key"] = ""
		m[raccoonKeyField] = secret
		return
	}
	m["key"] = secret
	delete(m, raccoonKeyField)
}

// ProtectRaccoonKeys migrates already-saved Raccoon keys before serving traffic.
func (s *Store) ProtectRaccoonKeys() error {
	needsProtection := func(m map[string]any) bool {
		return storedKeyRealm(m) == realm.Raccoon && strings.TrimSpace(truthyStr(m["key"])) != ""
	}
	for _, raw := range rawKeys(s.View()) {
		if m, ok := raw.(map[string]any); ok && needsProtection(m) {
			return s.Update(func(doc Doc) error {
				for _, row := range rawKeys(doc) {
					if key, ok := row.(map[string]any); ok && needsProtection(key) {
						secret := storedKeySecret(key)
						if strings.TrimSpace(truthyStr(key["deleted_at"])) != "" {
							secret = ""
						}
						setStoredKeySecret(key, secret)
					}
				}
				return nil
			})
		}
	}
	return nil
}

func cleanModelPatterns(v any) []string {
	var raw []string
	switch t := v.(type) {
	case string:
		raw = splitAny(t, ",;\n")
	case []any:
		for _, it := range t {
			raw = append(raw, anyToStr(it))
		}
	default:
		return []string{}
	}
	out := []string{}
	seen := map[string]bool{}
	for _, item := range raw {
		p := strings.ToLower(strings.TrimSpace(item))
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func splitAny(s, seps string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune(seps, r) })
}

func anyToStr(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(v)
}

func truthyStr(v any) string {
	s := anyToStr(v)
	if n, ok := v.(interface{ String() string }); ok {
		s = n.String()
		if s == "0" {
			return ""
		}
	}
	return s
}

// APIKeys returns the configured keys. Deleted entries are hidden unless
// includeDeleted is set. A legacy single `api_key` surfaces as one unbound
// entry, exactly like the legacy loader.
func (s *Store) APIKeys(includeDeleted bool) []APIKey {
	snap := s.refresh()
	if !includeDeleted {
		out := make([]APIKey, len(snap.activeKeys))
		copy(out, snap.activeKeys)
		return out
	}
	return parseAPIKeys(snap.doc, snap.customByID, true)
}

// LookupAPIKey maps a presented secret to its active APIKey in O(1) using the
// lock-free settings snapshot. Returns (zero, false) for unknown or disabled keys.
func (s *Store) LookupAPIKey(secret string) (APIKey, bool) {
	secret = strings.TrimSpace(secret)
	if secret == "" || s == nil {
		return APIKey{}, false
	}
	snap := s.refresh()
	k, ok := snap.keysBySecret[secret]
	if !ok || !k.Enabled {
		return APIKey{}, false
	}
	return k, true
}

func parseAPIKeys(d Doc, customByID map[string]CustomChannel, includeDeleted bool) []APIKey {
	stored, isList := d["api_keys"].([]any)
	if isList {
		out := []APIKey{}
		seenSecret := map[string]bool{}
		seenID := map[string]bool{}
		for _, raw := range stored {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			key := storedKeySecret(m)
			deleted := strings.TrimSpace(truthyStr(m["deleted_at"]))
			if key == "" && deleted == "" {
				continue
			}
			realmName := storedKeyRealm(m)
			missingRealm := ""
			if realmName != "" && !realm.Valid(realmName) {
				if _, ok := customByID[realmName]; !ok {
					missingRealm = realmName
					realmName = ""
				}
			}
			conc := intOf(m["concurrency_limit"])
			if conc == 0 {
				conc = intOf(m["max_concurrency"])
			}
			if conc < 0 {
				conc = 0
			}
			name := strings.TrimSpace(truthyStr(m["name"]))
			if name == "" {
				name = "未命名"
			}
			enabled := true
			if deleted != "" {
				enabled = false
			} else if b, ok := m["enabled"].(bool); ok && !b {
				enabled = false
			}
			debugMode, _ := m["debug"].(bool)
			e := APIKey{
				ID: truthyStr(m["id"]), Name: name, Key: key, Realm: realmName,
				Models: cleanModelPatterns(m["models"]), Accounts: cleanAccountPatterns(m["accounts"]),
				MistralScope:     mistralScopeOfKey(m),
				ConcurrencyLimit: conc,
				TPSLimit:          keyTPSLimit(m), Enabled: enabled, Debug: debugMode,
				CreatedAt:         truthyStr(m["created_at"]), DeletedAt: deleted,
				BoundRealmMissing: missingRealm,
			}
			if e.Key != "" {
				if seenSecret[e.Key] {
					continue
				}
				seenSecret[e.Key] = true
			}
			e.ID = uniqueKeyID(e.ID, seenID)
			seenID[e.ID] = true
			if !includeDeleted && e.DeletedAt != "" {
				continue
			}
			out = append(out, e)
		}
		return out
	}
	if set, _ := d["api_key_set"].(bool); set {
		if legacy := strings.TrimSpace(truthyStr(d["api_key"])); legacy != "" {
			return []APIKey{{ID: "legacy", Name: "默认（跟随面板切换）", Key: legacy, Models: []string{}, Enabled: true}}
		}
	}
	return []APIKey{}
}

func keyTPSLimit(m map[string]any) float64 {
	raw, ok := m["tps_limit"]
	if !ok {
		return 0 // inherit global
	}
	f := floatOf(raw)
	if f < -1 {
		return -1
	}
	if f > 1000 {
		return 1000
	}
	return f
}

// uniqueKeyID mirrors _unique_key_id except that, for an empty candidate, it
// derives a deterministic id (the legacy code mints a random one, which would
// make ids flap between reads of the same file).
func uniqueKeyID(candidate string, used map[string]bool) string {
	candidate = strings.TrimSpace(candidate)
	if candidate != "" && !used[candidate] {
		return candidate
	}
	base := candidate
	if base == "" {
		base = "key"
	}
	for i := 2; ; i++ {
		alt := fmt.Sprintf("%s-%d", base, i)
		if !used[alt] {
			return alt
		}
	}
}

// AllowsModel reports whether the key places no model restriction or model
// matches one of its patterns (fnmatch semantics, lower-cased).
func (k APIKey) AllowsModel(model string) bool {
	if len(k.Models) == 0 {
		return true
	}
	name := strings.ToLower(strings.TrimSpace(model))
	if name == "" {
		return false
	}
	for _, p := range k.Models {
		if FnMatchCase(name, p) {
			return true
		}
	}
	return false
}

// AllowsAccount reports whether the key places no account restriction or uid
// matches one of its patterns. An empty pattern list means "any account".
func (k APIKey) AllowsAccount(uid string) bool {
	if len(k.Accounts) == 0 {
		return true
	}
	name := strings.ToLower(strings.TrimSpace(uid))
	if name == "" {
		return false
	}
	for _, p := range k.Accounts {
		if FnMatchCase(name, p) {
			return true
		}
	}
	return false
}

// Restricted reports whether the key narrows the pickable accounts.
func (k APIKey) Restricted() bool { return len(k.Accounts) > 0 }

// cleanAccountPatterns keeps UID patterns lower-cased and de-duplicated; a
// pasted "u000012, u000013" list is accepted like the model patterns are.
func cleanAccountPatterns(v any) []string {
	return cleanModelPatterns(v)
}

var (
	fnMu    sync.RWMutex
	fnCache = map[string]*regexp.Regexp{}
)

// FnMatchCase is Python's fnmatch.fnmatchcase: * ? [seq] [!seq], where, unlike
// path.Match, `*` also matches '/'.
func FnMatchCase(name, pattern string) bool {
	fnMu.RLock()
	re, ok := fnCache[pattern]
	fnMu.RUnlock()
	if !ok {
		re = regexp.MustCompile(translateFnmatch(pattern))
		fnMu.Lock()
		if len(fnCache) < 4096 {
			fnCache[pattern] = re
		}
		fnMu.Unlock()
	}
	return re.MatchString(name)
}

func translateFnmatch(pat string) string {
	var b strings.Builder
	b.WriteString(`(?s)^`)
	rs := []rune(pat)
	for i := 0; i < len(rs); {
		c := rs[i]
		i++
		switch c {
		case '*':
			b.WriteString(`.*`)
		case '?':
			b.WriteString(`.`)
		case '[':
			j := i
			if j < len(rs) && rs[j] == '!' {
				j++
			}
			if j < len(rs) && rs[j] == ']' {
				j++
			}
			for j < len(rs) && rs[j] != ']' {
				j++
			}
			if j >= len(rs) {
				b.WriteString(`\[`)
			} else {
				stuff := string(rs[i:j])
				stuff = strings.ReplaceAll(stuff, `\`, `\\`)
				i = j + 1
				switch {
				case strings.HasPrefix(stuff, "!"):
					stuff = "^" + stuff[1:]
				case strings.HasPrefix(stuff, "^"):
					stuff = `\` + stuff
				}
				b.WriteString("[" + stuff + "]")
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString(`$`)
	return b.String()
}
