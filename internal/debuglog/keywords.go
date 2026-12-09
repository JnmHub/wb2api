package debuglog

import (
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"wb2api/internal/jsonx"
)

// KeywordFilter is immutable and shared by requests using one settings snapshot.
type KeywordFilter struct {
	Keywords []string
	pattern  *regexp.Regexp
}

func NewKeywordFilter(lines string) (*KeywordFilter, error) {
	var keywords, alternatives []string
	seen := map[string]bool{}
	for _, line := range strings.Split(lines, "\n") {
		word := strings.TrimSpace(line)
		lower := strings.ToLower(word)
		if word == "" || seen[lower] {
			continue
		}
		if utf8.RuneCountInString(word) > 128 || len(keywords) >= 32 {
			return nil, errors.New("最多 32 个关键词，每个最多 128 个字符")
		}
		seen[lower] = true
		keywords = append(keywords, word)
		alternatives = append(alternatives, regexp.QuoteMeta(word))
	}
	if len(keywords) == 0 {
		return nil, nil
	}
	return &KeywordFilter{Keywords: keywords, pattern: regexp.MustCompile("(?i)" + strings.Join(alternatives, "|"))}, nil
}

// Match reads decoded string values in the original body, before debug-body
// truncation or protocol conversion. Keep bounded excerpts, not entire prompts.
func (f *KeywordFilter) Match(raw []byte) []string {
	root, err := jsonx.UnmarshalObj(raw)
	if err != nil {
		return nil
	}
	var result []string
	var visit func(any)
	visit = func(value any) {
		if len(result) >= 32 {
			return
		}
		switch v := value.(type) {
		case *jsonx.Obj:
			v.Each(func(key string, child any) {
				if key != "data" || v.Get("type") != "base64" {
					visit(child)
				}
			})
		case []any:
			for _, child := range v {
				visit(child)
				if len(result) >= 32 {
					break
				}
			}
		case string:
			if strings.HasPrefix(v, "data:") && strings.Contains(v[:min(100, len(v))], ";base64,") {
				return
			}
			for len(v) > 0 && len(result) < 32 {
				loc := f.pattern.FindStringIndex(v)
				if loc == nil {
					break
				}
				start, end := loc[0], loc[1]
				for i := 0; i < 100 && start > 0 && v[start-1] != '\n'; i++ {
					_, n := utf8.DecodeLastRuneInString(v[:start])
					start -= n
				}
				for i := 0; i < 140 && end < len(v) && v[end] != '\n'; i++ {
					_, n := utf8.DecodeRuneInString(v[end:])
					end += n
				}
				result = append(result, strings.TrimSpace(v[start:end]))
				v = v[end:]
			}
		}
	}
	visit(root)
	return result
}
